package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// Clients give up on the metadata service very quickly, and don't necessarily
// retry. These tests ensure that it always responds well within that time, no
// matter how long it takes to obtain credentials.

const (
	// boto3's default timeout (metadata_service_timeout), for a single attempt
	clientTimeout = time.Second

	// limits per request, which leave an ample margin for slow machines
	maxP99     = 50 * time.Millisecond
	maxLatency = 250 * time.Millisecond

	// allocations by the credentials handler, including routing and logging
	maxAllocs = 40
)

// getCredentials makes the same sequence of requests as an SDK.
func getCredentials(client *http.Client, url string) (status int, body string, latencies []time.Duration, err error) {
	timed := func(method, path, token string) (int, string, error) {
		start := time.Now()
		status, _, body, err := request(client, method, url+path, token)
		latencies = append(latencies, time.Since(start))
		return status, body, err
	}

	_, token, err := timed("PUT", "/latest/api/token", "")
	if err != nil {
		return 0, "", latencies, err
	}
	_, role, err := timed("GET", credentialsPath, token)
	if err != nil {
		return 0, "", latencies, err
	}
	status, body, err = timed("GET", credentialsPath+role, token)
	return status, body, latencies, err
}

func checkLatencies(t *testing.T, latencies []time.Duration) {
	t.Helper()
	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p99 := latencies[len(latencies)*99/100]
	slowest := latencies[len(latencies)-1]
	t.Logf("%d requests: p50 %s, p99 %s, max %s", len(latencies), p50, p99, slowest)

	if raceEnabled {
		return // the race detector distorts timings, though the client's timeout applies
	}
	if p99 > maxP99 {
		t.Errorf("p99 latency of %s exceeds %s", p99, maxP99)
	}
	if slowest > maxLatency {
		t.Errorf("max latency of %s exceeds %s", slowest, maxLatency)
	}
}

// hungLoader never returns, not even when its context is cancelled.
func hungLoader(t *testing.T) (load loader, started chan struct{}) {
	started = make(chan struct{}, 1)
	return func(context.Context) (aws.Credentials, error) {
		started <- struct{}{}
		<-t.Context().Done() // until the test ends, before any cleanup
		return aws.Credentials{}, errLoad
	}, started
}

func waitFor(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for credentials to be loaded")
	}
}

// Regression test: credentials used to be loaded while handling the
// request, which took too long and caused clients to time out.
func TestFastWhileReloadHangs(t *testing.T) {
	hang, started := hungLoader(t)
	var changed atomic.Bool

	r := newRefresher(
		func(ctx context.Context) (aws.Credentials, error) {
			if changed.Load() {
				return hang(ctx)
			}
			return testCredential("a", 12*time.Hour), nil
		},
		func() string { return strconv.FormatBool(changed.Load()) },
	)
	go r.run(t.Context())
	server := startServer(t, &IMDSv2Service{Credentials: r.Current})

	changed.Store(true)
	waitFor(t, started)

	client := &http.Client{Timeout: clientTimeout}
	var latencies []time.Duration
	for range 200 {
		status, body, took, err := getCredentials(client, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if status != 200 || !strings.Contains(body, "key-a") {
			t.Fatalf("got %d %s", status, body)
		}
		latencies = append(latencies, took...)
	}
	checkLatencies(t, latencies)
}

func TestFastWhileInitialLoadHangs(t *testing.T) {
	hang, started := hungLoader(t)
	r := newRefresher(hang, func() string { return "" })
	go r.run(t.Context())
	server := startServer(t, &IMDSv2Service{Credentials: r.Current})
	waitFor(t, started)

	client := &http.Client{Timeout: clientTimeout}
	var latencies []time.Duration
	for range 200 {
		status, body, took, err := getCredentials(client, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusServiceUnavailable {
			t.Fatalf("got %d %s", status, body)
		}
		latencies = append(latencies, took...)
	}
	checkLatencies(t, latencies)
}

func TestFastAndConsistentUnderLoad(t *testing.T) {
	const clients, iterations = 50, 40

	// each load yields another credential
	var id atomic.Int64
	r := newRefresher(func(context.Context) (aws.Credentials, error) {
		return testCredential(strconv.FormatInt(id.Add(1), 10), time.Hour), nil
	}, nil)
	if _, err := r.reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	server := startServer(t, &IMDSv2Service{Credentials: r.Current})

	// reload continually
	ctx, cancel := context.WithCancel(t.Context())
	reloading := make(chan struct{})
	go func() {
		defer close(reloading)
		for ctx.Err() == nil {
			_, _ = r.reload(ctx)
			time.Sleep(100 * time.Microsecond)
		}
	}()

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		latencies []time.Duration
	)
	for range clients {
		wg.Go(func() {
			client := &http.Client{Timeout: clientTimeout, Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			for range iterations {
				status, body, took, err := getCredentials(client, server.URL)
				if err == nil {
					err = checkConsistent(status, body)
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				latencies = append(latencies, took...)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	cancel()
	<-reloading

	if t.Failed() {
		return
	}
	t.Logf("reloaded %d times", id.Load())
	if id.Load() < 10 {
		t.Error("credentials weren't reloaded during the test")
	}
	checkLatencies(t, latencies)
}

// checkConsistent ensures that the response isn't a mix of two credentials.
func checkConsistent(status int, body string) error {
	var got credentialsResponse
	if err := json.Unmarshal([]byte(body), &got); err != nil || status != 200 {
		return fmt.Errorf("got %d %s: %v", status, body, err)
	}
	id, _ := strings.CutPrefix(got.AccessKeyId, "key-")
	if got.SecretAccessKey != "secret-"+id || got.Token != "session-"+id {
		return fmt.Errorf("inconsistent credentials: %s", body)
	}
	return nil
}

type discardResponse struct{ header http.Header }

func (d discardResponse) Header() http.Header         { return d.header }
func (d discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (d discardResponse) WriteHeader(int)             {}

func credentialsRequest(tb testing.TB) func() {
	r := newRefresher(func(context.Context) (aws.Credentials, error) {
		return testCredential("a", time.Hour), nil
	}, nil)
	if _, err := r.reload(tb.Context()); err != nil {
		tb.Fatal(err)
	}
	router := newRouter(&IMDSv2Service{ServiceToken: testToken, Credentials: r.Current})
	req := httptest.NewRequest("GET", credentialsPath+roleName, nil)
	req.Header.Set(tokenHeader, testToken)
	return func() { router.ServeHTTP(discardResponse{http.Header{}}, req) }
}

// Reading files or parsing configuration takes far more allocations than
// this, so unlike timings it's a reliable indicator of work being added.
func TestCredentialsHandlerAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector adds allocations")
	}
	allocs := testing.AllocsPerRun(1000, credentialsRequest(t))
	t.Logf("%.0f allocations", allocs)
	if allocs > maxAllocs {
		t.Errorf("got %.0f allocations, want at most %d", allocs, maxAllocs)
	}
}

func BenchmarkCredentials(b *testing.B) {
	serve := credentialsRequest(b)
	b.ReportAllocs()
	for b.Loop() {
		serve()
	}
}
