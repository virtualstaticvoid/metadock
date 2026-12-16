package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const staticProfiles = `
[default]
aws_access_key_id = AKIADEFAULT
aws_secret_access_key = secret

[other]
aws_access_key_id = AKIAOTHER
aws_secret_access_key = secret
`

// startSTS starts a fake STS, which issues credentials derived from the access
// key used to sign the request. It returns the parameters of each request.
func startSTS(t *testing.T, expires time.Time) *[]map[string]string {
	t.Helper()
	requests := &[]map[string]string{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		params := map[string]string{}
		for key := range r.PostForm {
			params[key] = r.PostForm.Get(key)
		}
		*requests = append(*requests, params)

		_, key, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		key, _, _ = strings.Cut(key, "/")
		action := params["Action"]
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<%[1]sResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><%[1]sResult><Credentials>
			<AccessKeyId>ASIA-%[2]s</AccessKeyId><SecretAccessKey>issued</SecretAccessKey>
			<SessionToken>%[1]s</SessionToken><Expiration>%[3]s</Expiration>
			</Credentials></%[1]sResult></%[1]sResponse>`, action, key, expires.UTC().Format(time.RFC3339))
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	return requests
}

func TestLoadLongLivedKeys(t *testing.T) {
	home := newAWSHome(t)
	home.write("credentials", staticProfiles)
	expires := time.Now().Add(12 * time.Hour).Truncate(time.Second)
	startSTS(t, expires)

	for profile, want := range map[string]string{"default": "ASIA-AKIADEFAULT", "other": "ASIA-AKIAOTHER"} {
		got, err := newProfileLoader(profile)(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.AccessKeyID != want || got.SessionToken != "GetSessionToken" || !got.CanExpire || !got.Expires.Equal(expires) {
			t.Errorf("%s: got %+v", profile, got)
		}
	}
}

func TestLoadSessionKeys(t *testing.T) {
	home := newAWSHome(t)
	requests := startSTS(t, time.Now())
	load := newProfileLoader("default")

	// the same loader must see changes to the files
	for _, id := range []string{"a", "b"} {
		home.write("credentials", sessionProfile("default", id))
		got, err := load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.AccessKeyID != "key-"+id || got.SessionToken != "session-"+id || got.CanExpire {
			t.Errorf("got %+v", got)
		}
	}

	// since AWS doesn't permit it
	if len(*requests) != 0 {
		t.Errorf("unexpected STS requests: %v", *requests)
	}
}

func TestLoadAssumedRole(t *testing.T) {
	home := newAWSHome(t)
	home.write("credentials", staticProfiles)
	home.write("config", `
[profile role]
role_arn = arn:aws:iam::123456789012:role/test
source_profile = default

[profile long-role]
role_arn = arn:aws:iam::123456789012:role/test
source_profile = default
duration_seconds = 7200
`)
	requests := startSTS(t, time.Now().Add(time.Hour))

	for i, test := range []struct{ profile, duration string }{{"role", "3600"}, {"long-role", "7200"}} {
		got, err := newProfileLoader(test.profile)(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got.SessionToken != "AssumeRole" || !got.CanExpire {
			t.Errorf("%s: got %+v", test.profile, got)
		}
		if len(*requests) != i+1 || (*requests)[i]["DurationSeconds"] != test.duration {
			t.Errorf("%s: want duration %s, got requests %v", test.profile, test.duration, *requests)
		}
	}
}

func TestLoadCredentialProcess(t *testing.T) {
	home := newAWSHome(t)
	home.write("config", `
[default]
credential_process = echo '{"Version":1,"AccessKeyId":"key-a","SecretAccessKey":"secret-a","SessionToken":"session-a","Expiration":"2999-01-01T00:00:00Z"}'
`)
	got, err := newProfileLoader("default")(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessKeyID != "key-a" || !got.CanExpire || got.Expires.Year() != 2999 {
		t.Errorf("got %+v", got)
	}
}

func TestLoadFailures(t *testing.T) {
	home := newAWSHome(t)
	load := newProfileLoader("default")

	// Must not use the instance metadata service, as that's likely to be this
	// service, which would then be issuing itself with its own credentials.
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	metadata := startServer(t, &IMDSv2Service{Credentials: staticCredential(testCredential("self", time.Hour))})
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", metadata.URL)

	for name, content := range map[string]string{
		"missing profile": "",
		"no keys":         "[default]\nregion = eu-west-1\n",
		"partial keys":    "[default]\naws_access_key_id = key\n",
	} {
		home.write("credentials", content)
		if got, err := load(context.Background()); err == nil {
			t.Errorf("%s: expected an error, got %+v", name, got)
		}
	}
}

func TestLoadHonoursContext(t *testing.T) {
	home := newAWSHome(t)
	home.write("credentials", staticProfiles)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := newProfileLoader("default")(ctx); err == nil {
		t.Error("expected an error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %s", elapsed)
	}
}
