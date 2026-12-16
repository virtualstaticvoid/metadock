package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Version is set at build time, via -ldflags="-X main.Version=..."
var Version = "0.0.0"

const (
	DefaultPort             = "8080"
	DefaultMaxCredentialTTL = "30m"
)

// helper functions

func envOrDefault(key string, value string) string {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		return val
	}
	return value
}

func generateToken(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(bytes), nil
}

func parseMaxCredentialTTL(value string) (time.Duration, error) {
	ttl, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if ttl < 0 {
		return 0, fmt.Errorf("%q is negative", value)
	}
	return ttl, nil
}

// service entrypoint

func main() {
	versionFlag := flag.Bool("version", false, "Print the version and exit.")
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [aws-profile]\n\n", os.Args[0])
		fmt.Println("If \"aws-profile\" is provided, or the AWS_PROFILE environment variable is set, the app runs with that profile.")
	}
	flag.Parse()

	if *versionFlag {
		fmt.Printf("Version: %s\n", Version)
		return
	}

	log.Println("Starting MetaDock Service (IMDSv2)...")

	profile := envOrDefault("AWS_PROFILE", "default")
	if flag.NArg() > 0 {
		profile = flag.Arg(0)
	}
	log.Printf("Using AWS profile %q.\n", profile)

	maxCredentialTTL, err := parseMaxCredentialTTL(envOrDefault("METADOCK_MAX_CREDENTIAL_TTL", DefaultMaxCredentialTTL))
	if err != nil {
		log.Fatalf("Invalid METADOCK_MAX_CREDENTIAL_TTL: %v\n", err)
	}

	files, err := defaultAWSFiles()
	if err != nil {
		log.Fatalf("Unable to locate AWS configuration: %v\n", err)
	}

	serviceToken, err := generateToken(32)
	if err != nil {
		log.Fatalf("Unable to generate token: %v\n", err)
	}

	// context for background processing
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Credentials are only ever loaded in the background, since clients time out
	// long before AWS may respond. Until they're available the service is unhealthy.
	credentials := newRefresher(newProfileLoader(profile), files.fingerprint)
	go credentials.run(ctx)

	// setup HTTP server
	port := envOrDefault("PORT", DefaultPort)
	server := &http.Server{
		Addr: ":" + port,
		Handler: newRouter(&IMDSv2Service{
			ServiceToken:     serviceToken,
			Credentials:      credentials.Current,
			MaxCredentialTTL: maxCredentialTTL,
		}),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	// run the server in a goroutine so it doesn’t block
	go func() {
		log.Printf("Listening on port %s for all network interfaces.\n", port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server error: %v\n", err)
		}
	}()

	// wait for SIGINT/SIGTERM
	<-ctx.Done()
	log.Println("Shutting down server...")

	// context with timeout for shutdown
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("Server forced to shutdown: %v\n", err)
	}
	log.Println("Shutdown successfully.")
}
