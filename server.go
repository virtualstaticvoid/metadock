package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/gorilla/mux"
)

const (
	roleName = "metadock"

	tokenHeader    = "X-aws-ec2-metadata-token"
	tokenTTLHeader = "X-aws-ec2-metadata-token-ttl-seconds"
	maxTokenTTL    = 21600 // 6 hours, as per IMDSv2

	// the only format which all SDKs understand, and must be UTC
	timeFormat = "2006-01-02T15:04:05Z"

	// expiry reported when it isn't known and there is no maximum
	defaultCredentialTTL = time.Hour
)

// IMDSv2Service implements the subset of IMDSv2 which provides credentials.
//
// NB: clients have very short timeouts, e.g. boto3 makes a single attempt with
// a timeout of 1 second. Handlers must therefore only use what's in memory, and
// never access files, the network or anything else which may block.
type IMDSv2Service struct {
	ServiceToken string

	// Credentials returns the current credentials, or false if there are none.
	// It must not block.
	Credentials func() (aws.Credentials, bool)

	// MaxCredentialTTL limits the reported expiry, as clients hold on to
	// credentials until then and so won't notice any changes. Zero for no limit.
	MaxCredentialTTL time.Duration
}

type credentialsResponse struct {
	Code            string
	LastUpdated     string
	Type            string
	AccessKeyId     string
	SecretAccessKey string
	Token           string
	Expiration      string
}

func newRouter(svc *IMDSv2Service) http.Handler {
	router := mux.NewRouter()
	router.Use(loggingMiddleware)

	router.HandleFunc("/", svc.rootHandler).Methods("GET")
	router.HandleFunc("/latest/api/token", svc.tokenHandler).Methods("PUT")
	router.HandleFunc("/latest/meta-data/iam/security-credentials", svc.requireToken(svc.credentialsHandler)).Methods("GET")
	router.HandleFunc("/latest/meta-data/iam/security-credentials/", svc.requireToken(svc.credentialsHandler)).Methods("GET")
	router.HandleFunc("/latest/meta-data/iam/security-credentials/{role}", svc.requireToken(svc.roleCredentialsHandler)).Methods("GET")
	router.HandleFunc("/health/", svc.healthHandler).Methods("GET")

	return router
}

// middleware

type loggingResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.statusCode = code
	lrw.ResponseWriter.WriteHeader(code)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := &loggingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(lrw, r)

		duration := time.Since(start)
		log.Printf("%s %s %d %s (from %s, ua=%q)\n",
			r.Method,
			r.URL.Path,
			lrw.statusCode,
			duration,
			r.RemoteAddr,
			r.UserAgent(),
		)
	})
}

func (svc *IMDSv2Service) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get(tokenHeader)
		if subtle.ConstantTimeCompare([]byte(token), []byte(svc.ServiceToken)) != 1 {
			// must be a 401, as that's what makes SDKs request a new
			// token, which they need to do after this service restarts
			log.Println("Token mismatched error.")
			http.Error(w, "", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// IMDS implementation

// url: / (root)
func (svc *IMDSv2Service) rootHandler(w http.ResponseWriter, _ *http.Request) {
	writeText(w, "MetaDock")
}

// url: /latest/api/token
func (svc *IMDSv2Service) tokenHandler(w http.ResponseWriter, r *http.Request) {
	ttl, err := strconv.Atoi(r.Header.Get(tokenTTLHeader))
	if err != nil || ttl < 1 || ttl > maxTokenTTL {
		ttl = maxTokenTTL
	}

	// required by some SDKs, e.g. Go
	w.Header().Set(tokenTTLHeader, strconv.Itoa(ttl))
	writeText(w, svc.ServiceToken)
}

// url: /latest/meta-data/iam/security-credentials/
func (svc *IMDSv2Service) credentialsHandler(w http.ResponseWriter, _ *http.Request) {
	writeText(w, roleName)
}

// url: /latest/meta-data/iam/security-credentials/{role}
func (svc *IMDSv2Service) roleCredentialsHandler(w http.ResponseWriter, _ *http.Request) {
	credential, ok := svc.Credentials()
	if !ok {
		http.Error(w, "No valid credentials available.", http.StatusServiceUnavailable)
		return
	}

	now := time.Now()
	writeJSON(w, http.StatusOK, credentialsResponse{
		Code:            "Success",
		LastUpdated:     now.UTC().Format(timeFormat),
		Type:            "AWS-HMAC",
		AccessKeyId:     credential.AccessKeyID,
		SecretAccessKey: credential.SecretAccessKey,
		Token:           credential.SessionToken,
		Expiration:      svc.reportedExpiry(now, credential).UTC().Format(timeFormat),
	})
}

func (svc *IMDSv2Service) reportedExpiry(now time.Time, credential aws.Credentials) time.Time {
	ttl := svc.MaxCredentialTTL
	if ttl == 0 {
		if credential.CanExpire {
			return credential.Expires
		}
		ttl = defaultCredentialTTL
	}

	limit := now.Add(ttl)
	if credential.CanExpire && credential.Expires.Before(limit) {
		return credential.Expires
	}
	return limit
}

// url: /health/
func (svc *IMDSv2Service) healthHandler(w http.ResponseWriter, _ *http.Request) {
	if _, ok := svc.Credentials(); !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "no valid credentials"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// helper functions

func writeText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, text)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		log.Printf("JSON encode error: %v\n", err)
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
