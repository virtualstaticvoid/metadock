package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
)

const credentialsPath = "/latest/meta-data/iam/security-credentials/"

func TestToken(t *testing.T) {
	server := startServer(t, &IMDSv2Service{Credentials: noCredential})

	for requested, want := range map[string]string{
		"":       "21600",
		"60":     "60",
		"21600":  "21600",
		"999999": "21600",
		"0":      "21600",
		"bogus":  "21600",
	} {
		req, _ := http.NewRequest("PUT", server.URL+"/latest/api/token", nil)
		req.Header.Set(tokenTTLHeader, requested)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get(tokenTTLHeader); resp.StatusCode != 200 || got != want {
			t.Errorf("requested TTL %q: got status %d, TTL %q, want %q", requested, resp.StatusCode, got, want)
		}
	}

	if _, _, body := mustRequest(t, "PUT", server.URL+"/latest/api/token", ""); body != testToken {
		t.Errorf("got token %q", body)
	}
	if status, _, _ := mustRequest(t, "GET", server.URL+"/latest/api/token", ""); status != http.StatusMethodNotAllowed {
		t.Errorf("GET token: got status %d", status)
	}
}

func TestTokenIsRequired(t *testing.T) {
	server := startServer(t, &IMDSv2Service{Credentials: staticCredential(testCredential("a", time.Hour))})

	for _, path := range []string{credentialsPath, credentialsPath + roleName} {
		for _, token := range []string{"", "wrong"} {
			// SDKs only request a new token upon a 401
			if status, _, body := mustRequest(t, "GET", server.URL+path, token); status != http.StatusUnauthorized {
				t.Errorf("%s with token %q: got status %d: %s", path, token, status, body)
			}
		}
	}
}

func TestRoleName(t *testing.T) {
	server := startServer(t, &IMDSv2Service{Credentials: noCredential})

	for _, path := range []string{credentialsPath, "/latest/meta-data/iam/security-credentials"} {
		if status, _, body := mustRequest(t, "GET", server.URL+path, testToken); status != 200 || body != roleName {
			t.Errorf("%s: got %d %q", path, status, body)
		}
	}
}

func TestRoleCredentials(t *testing.T) {
	credential := testCredential("a", time.Hour)
	// must be reported as UTC, whatever the time zone is
	credential.Expires = credential.Expires.In(time.FixedZone("test", 2*60*60))
	server := startServer(t, &IMDSv2Service{Credentials: staticCredential(credential)})

	status, header, body := mustRequest(t, "GET", server.URL+credentialsPath+roleName, testToken)
	if status != 200 || header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("got status %d, headers %v", status, header)
	}

	var got map[string]string
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(timeFormat, got["LastUpdated"]); err != nil {
		t.Error(err)
	}
	delete(got, "LastUpdated")

	want := map[string]string{
		"Code":            "Success",
		"Type":            "AWS-HMAC",
		"AccessKeyId":     "key-a",
		"SecretAccessKey": "secret-a",
		"Token":           "session-a",
		"Expiration":      credential.Expires.UTC().Format("2006-01-02T15:04:05Z"),
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s: got %q, want %q", key, got[key], value)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got unexpected fields: %v", got)
	}
}

func TestReportedExpiry(t *testing.T) {
	now := time.Now()
	for name, test := range map[string]struct {
		limit, ttl, want time.Duration
	}{
		"limited":              {30 * time.Minute, 12 * time.Hour, 30 * time.Minute},
		"expires before limit": {30 * time.Minute, 10 * time.Minute, 10 * time.Minute},
		"no limit":             {0, 12 * time.Hour, 12 * time.Hour},
		"unknown expiry":       {30 * time.Minute, 0, 30 * time.Minute},
		"unknown, no limit":    {0, 0, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			credential := aws.Credentials{CanExpire: test.ttl != 0, Expires: now.Add(test.ttl)}
			svc := &IMDSv2Service{MaxCredentialTTL: test.limit}
			if got := svc.reportedExpiry(now, credential).Sub(now); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}

func TestUnavailableWithoutCredentials(t *testing.T) {
	server := startServer(t, &IMDSv2Service{Credentials: noCredential})

	for _, path := range []string{credentialsPath + roleName, "/health/"} {
		if status, _, _ := mustRequest(t, "GET", server.URL+path, testToken); status != http.StatusServiceUnavailable {
			t.Errorf("%s: got status %d", path, status)
		}
	}
}

func TestHealthy(t *testing.T) {
	server := startServer(t, &IMDSv2Service{Credentials: staticCredential(testCredential("a", time.Hour))})

	if status, _, body := mustRequest(t, "GET", server.URL+"/health/", ""); status != 200 || body != `{"status":"ok"}` {
		t.Errorf("got %d %s", status, body)
	}
}

// Uses the AWS SDK as the client, including recovery
// from the service restarting with another token.
func TestWithAWSSDK(t *testing.T) {
	svc := &IMDSv2Service{Credentials: staticCredential(testCredential("a", time.Hour))}
	server := startServer(t, svc)

	provider := ec2rolecreds.New(func(o *ec2rolecreds.Options) {
		o.Client = imds.New(imds.Options{
			Endpoint:          server.URL,
			ClientEnableState: imds.ClientEnabled,
			EnableFallback:    aws.FalseTernary, // IMDSv2 only
		})
	})

	for _, token := range []string{testToken, "token-after-restart"} {
		server.Config.Handler = newRouter(&IMDSv2Service{ServiceToken: token, Credentials: svc.Credentials})

		credential, err := provider.Retrieve(context.Background())
		if err != nil {
			t.Fatalf("with %s: %v", token, err)
		}
		if credential.AccessKeyID != "key-a" || credential.SecretAccessKey != "secret-a" || credential.SessionToken != "session-a" {
			t.Errorf("with %s: got %+v", token, credential)
		}
	}
}

func TestParseMaxCredentialTTL(t *testing.T) {
	for value, want := range map[string]time.Duration{DefaultMaxCredentialTTL: 30 * time.Minute, "0": 0, "1h": time.Hour} {
		if got, err := parseMaxCredentialTTL(value); err != nil || got != want {
			t.Errorf("%q: got %s, %v", value, got, err)
		}
	}
	for _, value := range []string{"-1m", "30", "bogus"} {
		if _, err := parseMaxCredentialTTL(value); err == nil {
			t.Errorf("%q: expected an error", value)
		}
	}
}
