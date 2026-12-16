package main

import (
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const testToken = "test-token"

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

// testCredential returns a credential where all its parts contain the id, so
// that a mix of two credentials can be detected.
func testCredential(id string, ttl time.Duration) aws.Credentials {
	credential := aws.Credentials{
		Source:          "test",
		AccessKeyID:     "key-" + id,
		SecretAccessKey: "secret-" + id,
		SessionToken:    "session-" + id,
	}
	if ttl != 0 {
		credential.CanExpire = true
		credential.Expires = time.Now().Add(ttl)
	}
	return credential
}

func staticCredential(credential aws.Credentials) func() (aws.Credentials, bool) {
	return func() (aws.Credentials, bool) { return credential, true }
}

func noCredential() (aws.Credentials, bool) { return aws.Credentials{}, false }

var errLoad = errors.New("load failed")

func startServer(t testing.TB, svc *IMDSv2Service) *httptest.Server {
	t.Helper()
	svc.ServiceToken = testToken
	server := httptest.NewServer(newRouter(svc))
	t.Cleanup(server.Close)
	return server
}

// request makes a request with the timeout which boto3 uses.
func request(client *http.Client, method, url, token string) (int, http.Header, string, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return 0, nil, "", err
	}
	if token != "" {
		req.Header.Set(tokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body), err
}

func mustRequest(t *testing.T, method, url, token string) (int, http.Header, string) {
	t.Helper()
	client := &http.Client{Timeout: clientTimeout}
	status, header, body, err := request(client, method, url, token)
	if err != nil {
		t.Fatal(err)
	}
	return status, header, body
}

// awsHome is a temporary ~/.aws directory.
type awsHome struct {
	t   testing.TB
	dir string
}

// newAWSHome creates an empty ~/.aws directory and isolates the AWS SDK from
// the actual environment.
func newAWSHome(t *testing.T) awsHome {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".aws")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_PROFILE", "AWS_ENDPOINT_URL", "AWS_LOGIN_CACHE_DIRECTORY",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("HOME", home)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_REGION", "eu-west-1")
	return awsHome{t, dir}
}

func (h awsHome) path(name string) string { return filepath.Join(h.dir, name) }

func (h awsHome) write(name, content string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(name), []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h awsHome) rename(from, to string) {
	h.t.Helper()
	if err := os.Rename(h.path(from), h.path(to)); err != nil {
		h.t.Fatal(err)
	}
}

func (h awsHome) remove(name string) {
	h.t.Helper()
	if err := os.Remove(h.path(name)); err != nil {
		h.t.Fatal(err)
	}
}

// sessionProfile renders a profile with temporary keys, as is
// commonly copied from the AWS access portal.
func sessionProfile(profile, id string) string {
	return "[" + profile + "]\n" +
		"aws_access_key_id = key-" + id + "\n" +
		"aws_secret_access_key = secret-" + id + "\n" +
		"aws_session_token = session-" + id + "\n"
}
