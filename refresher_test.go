package main

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// fakeHost simulates the host's files and loading credentials from them. Tests
// run using a fake clock, so hours pass instantly and timings are exact.
type fakeHost struct {
	*refresher

	mu     sync.Mutex
	files  string
	result func() (aws.Credentials, error)
	loads  int
}

func startFakeHost(t *testing.T, result func() (aws.Credentials, error)) *fakeHost {
	host := &fakeHost{files: "initial", result: result}
	host.refresher = newRefresher(
		func(context.Context) (aws.Credentials, error) {
			host.mu.Lock()
			host.loads++
			result := host.result
			host.mu.Unlock()
			return result()
		},
		func() string {
			host.mu.Lock()
			defer host.mu.Unlock()
			return host.files
		},
	)
	go host.run(t.Context())
	synctest.Wait()
	return host
}

func (h *fakeHost) change(files string, result func() (aws.Credentials, error)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files = files
	h.result = result
}

func (h *fakeHost) expectLoads(t *testing.T, want int) {
	t.Helper()
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.loads != want {
		t.Errorf("got %d loads, want %d", h.loads, want)
	}
}

// expectKey checks which credential is current, or none if the id is empty.
func (h *fakeHost) expectKey(t *testing.T, id string) {
	t.Helper()
	synctest.Wait()
	got, ok := h.Current()
	if ok != (id != "") || (ok && got.AccessKeyID != "key-"+id) {
		t.Errorf("got %q (%v), want id %q", got.AccessKeyID, ok, id)
	}
}

func issue(id string, ttl time.Duration) func() (aws.Credentials, error) {
	return func() (aws.Credentials, error) { return testCredential(id, ttl), nil }
}

func fail() (aws.Credentials, error) { return aws.Credentials{}, errLoad }

func TestReloadsWhenFilesChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 12*time.Hour))
		host.expectKey(t, "a")

		time.Sleep(time.Hour)
		host.expectLoads(t, 1) // nothing changed

		host.change("changed", issue("b", 12*time.Hour))
		time.Sleep(2 * pollInterval)
		host.expectKey(t, "b")
		host.expectLoads(t, 2)
	})
}

func TestWaitsForFilesToSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 12*time.Hour))

		for _, files := range []string{"1", "2", "3", "4"} {
			host.change(files, issue("b", 12*time.Hour))
			time.Sleep(pollInterval)
			host.expectLoads(t, 1)
		}
		time.Sleep(pollInterval)
		host.expectLoads(t, 2)
		host.expectKey(t, "b")
	})
}

func TestReloadsAgainWhenFilesChangeWhileLoading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 12*time.Hour))

		host.change("slow", func() (aws.Credentials, error) {
			time.Sleep(10 * time.Second)
			return testCredential("slow", 12*time.Hour), nil
		})
		time.Sleep(5 * time.Second)
		host.expectLoads(t, 2)
		host.expectKey(t, "a") // still available while loading

		host.change("final", issue("final", 12*time.Hour))
		time.Sleep(10 * time.Second)
		host.expectLoads(t, 3)
		host.expectKey(t, "final")
	})
}

func TestRenewsBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 12*time.Hour))
		host.change("initial", issue("b", 12*time.Hour))

		time.Sleep(12*time.Hour - refreshLead - time.Second)
		host.expectLoads(t, 1)
		time.Sleep(time.Second)
		host.expectKey(t, "b")
		host.expectLoads(t, 2)
	})
}

func TestUnknownExpiryIsNotRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 0))
		time.Sleep(48 * time.Hour)
		host.expectLoads(t, 1)
		host.expectKey(t, "a")
	})
}

// e.g. `aws login`, which yields the same credentials until they expire
func TestRenewalYieldingSameCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var current aws.Credentials
		host := startFakeHost(t, func() (aws.Credentials, error) {
			if !current.CanExpire || isExpired(current) {
				current = testCredential("a", 15*time.Minute)
			}
			return current, nil
		})

		for range 60 * 60 {
			time.Sleep(time.Second)
			host.expectKey(t, "a") // without interruption
		}
		host.mu.Lock()
		defer host.mu.Unlock()
		if host.loads > 30 {
			t.Errorf("excessive loading: %d in an hour", host.loads)
		}
	})
}

func TestFailureKeepsCredentialsUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", time.Hour))
		host.change("broken", fail)

		time.Sleep(time.Hour - time.Second)
		host.expectKey(t, "a")
		time.Sleep(time.Second)
		host.expectKey(t, "")

		// recovers by itself
		host.change("broken", issue("b", time.Hour))
		time.Sleep(maxRetryDelay)
		host.expectKey(t, "b")
	})
}

func TestFailureDropsCredentialsOfUnknownExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, issue("a", 0))
		host.change("deleted", fail)
		time.Sleep(2 * pollInterval)
		host.expectKey(t, "")
	})
}

func TestStartsWithoutCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := startFakeHost(t, fail)
		host.expectKey(t, "")

		time.Sleep(time.Hour)
		host.expectKey(t, "")

		// logging in takes effect promptly, despite having backed off
		host.change("logged in", issue("a", time.Hour))
		time.Sleep(2 * pollInterval)
		host.expectKey(t, "a")
	})
}

func TestRejectsUnusableCredentials(t *testing.T) {
	for name, result := range map[string]func() (aws.Credentials, error){
		"expired":    issue("a", -time.Second),
		"incomplete": func() (aws.Credentials, error) { return aws.Credentials{}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := startFakeHost(t, result)
				host.expectKey(t, "")
				time.Sleep(time.Minute)
				host.expectLoads(t, 6) // after 0, 1, 3, 7, 15 and 31s
			})
		})
	}
}

func TestLoadingIsTimeLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRefresher(func(ctx context.Context) (aws.Credentials, error) {
			<-ctx.Done()
			return aws.Credentials{}, ctx.Err()
		}, func() string { return "" })

		start := time.Now()
		if _, err := r.reload(t.Context()); err == nil {
			t.Error("expected an error")
		}
		if elapsed := time.Since(start); elapsed != loadTimeout {
			t.Errorf("took %s", elapsed)
		}
	})
}

func TestRetryDelay(t *testing.T) {
	for failures, want := range map[int]time.Duration{
		0: time.Second, 1: 2 * time.Second, 5: 32 * time.Second, 6: time.Minute, 1000: time.Minute,
	} {
		if got := retryDelay(failures); got != want {
			t.Errorf("after %d failures: got %s, want %s", failures, got, want)
		}
	}
}

// The complete chain, using actual files and the AWS SDK.
func TestRefreshFromFiles(t *testing.T) {
	home := newAWSHome(t)
	files, err := defaultAWSFiles()
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		host := &fakeHost{refresher: newRefresher(newProfileLoader("default"), files.fingerprint)}
		go host.run(t.Context())
		host.expectKey(t, "")

		step := func(name, want string, change func()) {
			t.Helper()
			t.Log(name)
			change()
			time.Sleep(2 * pollInterval)
			host.expectKey(t, want)
		}
		step("create", "a", func() { home.write("credentials", sessionProfile("default", "a")) })
		step("edit", "b", func() { home.write("credentials", sessionProfile("default", "b")) })
		step("atomic rename", "c", func() {
			home.write("credentials.tmp", sessionProfile("default", "c"))
			home.rename("credentials.tmp", "credentials")
		})
		step("delete", "", func() { home.remove("credentials") })
		step("recreate", "d", func() { home.write("credentials", sessionProfile("default", "d")) })
		step("another profile", "d", func() {
			home.write("credentials", sessionProfile("default", "d")+sessionProfile("other", "x"))
		})
	})
}
