package main

import (
	"context"
	"errors"
	"log"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const (
	// how often the host's files are checked for changes
	pollInterval = time.Second

	// limit for a single attempt to load credentials
	loadTimeout = 30 * time.Second

	// How long before expiry to renew credentials. SDKs start renewing up to 20
	// minutes before expiry, and botocore may even extend the expiry of
	// credentials with less than that remaining, so renew before they would.
	refreshLead = 20 * time.Minute

	// minimum time between scheduled renewals, for when renewing yields the
	// same credentials again
	minRefreshInterval = time.Minute

	// delay between attempts after failures, doubling from min to max
	minRetryDelay = time.Second
	maxRetryDelay = time.Minute
)

// refresher keeps credentials up to date in the background.
//
// All slow work happens on the goroutine calling run. It publishes the
// credentials atomically, so that Current never waits: not for disk, network
// or locks.
type refresher struct {
	load        loader
	fingerprint func() string

	credential atomic.Pointer[aws.Credentials]
}

func newRefresher(load loader, fingerprint func() string) *refresher {
	return &refresher{load: load, fingerprint: fingerprint}
}

// Current returns the credentials, or false if there are none which are valid.
func (r *refresher) Current() (aws.Credentials, bool) {
	credential := r.credential.Load()
	if credential == nil || isExpired(*credential) {
		return aws.Credentials{}, false
	}
	return *credential, true
}

// run loads the credentials, and then reloads them whenever the host's files
// change or the credentials are due to expire, until the context is cancelled.
func (r *refresher) run(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var (
		loaded   = r.fingerprint() // as of the last load
		previous = loaded          // as of the last poll
		failures = 0
		next     time.Time // next scheduled load, zero if none
	)

	reload := func() {
		credential, err := r.reload(ctx)
		if err != nil {
			delay := retryDelay(failures)
			failures++
			next = wallClock().Add(delay)
			if ctx.Err() == nil {
				log.Printf("Unable to load credentials, retrying in %s or when the AWS configuration changes: %v\n", delay, err)
			}
			return
		}
		failures = 0
		next = nextRefresh(wallClock(), credential)
	}

	log.Println("Loading credentials...")
	reload()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		// wait for the files to settle, as they may only be partially written
		current := r.fingerprint()
		settled := current == previous
		previous = current

		switch {
		case current != loaded && settled:
			log.Println("AWS configuration changed, reloading credentials...")
			failures = 0
		case !next.IsZero() && !wallClock().Before(next):
			log.Println("Renewing credentials...")
		default:
			continue
		}

		// use the fingerprint from before loading, so that
		// changes made while loading cause another reload
		loaded = current
		reload()
	}
}

func (r *refresher) reload(ctx context.Context) (aws.Credentials, error) {
	ctx, cancel := context.WithTimeout(ctx, loadTimeout)
	defer cancel()

	credential, err := r.load(ctx)
	if err == nil && !credential.HasKeys() {
		err = errors.New("credentials are incomplete")
	}
	if err == nil && isExpired(credential) {
		err = errors.New("credentials have expired")
	}
	if err != nil {
		// Keep serving the previous credentials, as they remain valid until they
		// expire. If that isn't known then there's no telling whether they still
		// are, and they'd otherwise be served forever.
		if existing := r.credential.Load(); existing != nil && !existing.CanExpire {
			r.credential.Store(nil)
		}
		return aws.Credentials{}, err
	}

	r.credential.Store(&credential)

	expires := "at an unknown time"
	if credential.CanExpire {
		expires = "at " + credential.Expires.UTC().Format(time.RFC3339)
	}
	log.Printf("Loaded credentials from %s, expires %s.\n", credential.Source, expires)

	return credential, nil
}

func isExpired(credential aws.Credentials) bool {
	return credential.CanExpire && !wallClock().Before(credential.Expires)
}

// nextRefresh returns when to renew the credential, or zero if not applicable.
func nextRefresh(now time.Time, credential aws.Credentials) time.Time {
	if !credential.CanExpire {
		return time.Time{}
	}

	expires := credential.Expires
	next := expires.Add(-min(refreshLead, expires.Sub(now)/2))
	if earliest := now.Add(minRefreshInterval); next.Before(earliest) {
		next = earliest
	}
	if next.After(expires) {
		next = expires
	}
	return next
}

func retryDelay(failures int) time.Duration {
	delay := minRetryDelay
	for ; failures > 0 && delay < maxRetryDelay; failures-- {
		delay *= 2
	}
	return min(delay, maxRetryDelay)
}

// wallClock returns the time without its monotonic reading, which stops while
// the host is suspended and would delay renewals after a laptop resumes.
func wallClock() time.Time {
	return time.Now().Round(0)
}
