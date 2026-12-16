package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/logincreds"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"
)

// awsFiles locates the host files which credentials are derived from.
type awsFiles struct {
	files []string // individual files
	dirs  []string // directories of cached tokens (*.json)
}

// defaultAWSFiles returns the same locations as used by the AWS SDK.
func defaultAWSFiles() (awsFiles, error) {
	// only the directory is needed, so the keys are immaterial
	ssoToken, err := ssocreds.StandardCachedTokenFilepath("metadock")
	if err != nil {
		return awsFiles{}, err
	}
	loginToken, err := logincreds.StandardCachedTokenFilepath("metadock", os.Getenv("AWS_LOGIN_CACHE_DIRECTORY"))
	if err != nil {
		return awsFiles{}, err
	}

	return awsFiles{
		files: []string{
			envOrDefault("AWS_CONFIG_FILE", config.DefaultSharedConfigFilename()),
			envOrDefault("AWS_SHARED_CREDENTIALS_FILE", config.DefaultSharedCredentialsFilename()),
		},
		dirs: []string{
			filepath.Dir(ssoToken),   // aws sso login
			filepath.Dir(loginToken), // aws login
		},
	}, nil
}

// fingerprint summarises the content of the files, so that any change to them
// can be detected. Content is used, instead of file system events or
// modification times, since neither are dependable for directories which are
// mounted into a container. The files are few and small, so this is cheap.
//
// Missing files are valid, since they may be created later.
func (a awsFiles) fingerprint() string {
	hash := sha256.New()

	add := func(path string) {
		content, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(hash, "%q unreadable\n", path)
			return
		}
		fmt.Fprintf(hash, "%q %d\n", path, len(content))
		_, _ = hash.Write(content)
	}

	for _, path := range a.files {
		add(path)
	}
	for _, dir := range a.dirs {
		entries, err := os.ReadDir(dir) // sorted by name
		if err != nil {
			_, _ = io.WriteString(hash, "no directory\n")
			continue
		}
		for _, entry := range entries {
			if filepath.Ext(entry.Name()) == ".json" {
				add(filepath.Join(dir, entry.Name()))
			}
		}
	}

	return hex.EncodeToString(hash.Sum(nil))
}
