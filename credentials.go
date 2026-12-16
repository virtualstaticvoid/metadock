package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// assumeRoleDuration replaces the SDK's 15 minute default for profiles which
// don't set duration_seconds. It is the AWS CLI's default, and the maximum
// which is always permitted (including when role chaining).
const assumeRoleDuration = time.Hour

// loader obtains credentials. It may be slow, since it can call AWS, so it
// must never be called while handling a request.
type loader func(ctx context.Context) (aws.Credentials, error)

// newProfileLoader returns a loader for the given AWS profile.
func newProfileLoader(profile string) loader {
	return func(ctx context.Context) (aws.Credentials, error) {
		// the SDK only reads the profile when loading the configuration,
		// so it has to be loaded afresh to see changes made on the host
		cfg, err := config.LoadDefaultConfig(ctx,
			config.WithSharedConfigProfile(profile),
			// Without this, a profile lacking credentials falls back to the
			// instance metadata service, which is usually this very service!
			config.WithEC2IMDSClientEnableState(imds.ClientDisabled),
			config.WithAssumeRoleCredentialOptions(func(o *stscreds.AssumeRoleOptions) {
				if o.Duration == 0 {
					o.Duration = assumeRoleDuration
				}
			}),
		)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("load AWS configuration: %w", err)
		}

		credential, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("retrieve credentials: %w", err)
		}

		// Long-lived keys are exchanged for session credentials. Keys which
		// already have a session token are temporary, though their expiry isn't
		// known, and AWS doesn't allow them to be used with GetSessionToken.
		if !credential.CanExpire && credential.SessionToken == "" {
			return createTemporaryCredential(ctx, cfg)
		}

		return credential, nil
	}
}

func createTemporaryCredential(ctx context.Context, cfg aws.Config) (aws.Credentials, error) {
	resp, err := sts.NewFromConfig(cfg).GetSessionToken(ctx, &sts.GetSessionTokenInput{})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("create temporary credential: %w", err)
	}

	cred := resp.Credentials
	if cred == nil || cred.Expiration == nil {
		return aws.Credentials{}, errors.New("create temporary credential: incomplete response from STS")
	}

	return aws.Credentials{
		Source:          "GetSessionToken",
		AccessKeyID:     aws.ToString(cred.AccessKeyId),
		SecretAccessKey: aws.ToString(cred.SecretAccessKey),
		SessionToken:    aws.ToString(cred.SessionToken),
		Expires:         *cred.Expiration,
		CanExpire:       true,
	}, nil
}
