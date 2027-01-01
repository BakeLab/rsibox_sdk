package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
)

type s3MountSpec struct {
	Bucket    string
	Prefix    string
	MountPath string
	ReadOnly  bool
}

func (m s3MountSpec) SourceURI() string {
	if m.Prefix != "" {
		return "s3://" + m.Bucket + "/" + m.Prefix
	}
	return "s3://" + m.Bucket
}

type s3MountOptions struct {
	Endpoint string
	Region   string
	CacheDir string
}

var (
	s3BucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3RegionPattern = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)
)

func parseS3MountSpec(raw string) (s3MountSpec, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "s3://") {
		return s3MountSpec{}, fmt.Errorf("invalid --s3-mount %q (expected s3://<bucket>[/<prefix>]:<guest_mount_path>[:ro|rw])", raw)
	}
	rest := strings.TrimPrefix(s, "s3://")
	parts := strings.Split(rest, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return s3MountSpec{}, fmt.Errorf("invalid --s3-mount %q (expected s3://<bucket>[/<prefix>]:<guest_mount_path>[:ro|rw])", raw)
	}
	source, mountRaw := parts[0], parts[1]
	readOnly := true
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			readOnly = true
		case "rw":
			readOnly = false
		default:
			return s3MountSpec{}, fmt.Errorf("invalid --s3-mount mode %q in %q (expected ro or rw)", parts[2], raw)
		}
	}

	bucket, prefix, _ := strings.Cut(source, "/")
	if !s3BucketPattern.MatchString(bucket) || strings.Contains(bucket, "..") {
		return s3MountSpec{}, fmt.Errorf("invalid S3 bucket name %q in --s3-mount %q", bucket, raw)
	}
	if prefix != "" {
		if strings.HasPrefix(prefix, "/") || hasUnsafeShellChars(prefix) {
			return s3MountSpec{}, fmt.Errorf("invalid S3 prefix %q in --s3-mount %q", prefix, raw)
		}
		for _, seg := range strings.Split(prefix, "/") {
			if seg == "." || seg == ".." {
				return s3MountSpec{}, fmt.Errorf("invalid S3 prefix %q in --s3-mount %q", prefix, raw)
			}
		}
	}

	mountPath, err := validateGuestAbsPath(mountRaw, "--s3-mount path")
	if err != nil {
		return s3MountSpec{}, err
	}

	return s3MountSpec{
		Bucket:    bucket,
		Prefix:    prefix,
		MountPath: mountPath,
		ReadOnly:  readOnly,
	}, nil
}

func validateS3MountOptions(endpoint, region, cacheDir string) (s3MountOptions, error) {
	opts := s3MountOptions{}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint != "" {
		if hasUnsafeShellChars(endpoint) {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-endpoint %q", endpoint)
		}
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-endpoint %q (expected http:// or https:// URL)", endpoint)
		}
		if u.User != nil {
			return s3MountOptions{}, errors.New("--s3-endpoint must not embed credentials; set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in the environment")
		}
		opts.Endpoint = endpoint
	}

	region = strings.TrimSpace(region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if region != "" {
		if !s3RegionPattern.MatchString(region) {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-region %q", region)
		}
		opts.Region = region
	}

	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir != "" {
		cleaned, err := validateGuestAbsPath(cacheDir, "--s3-cache")
		if err != nil {
			return s3MountOptions{}, err
		}
		opts.CacheDir = cleaned
	}
	return opts, nil
}

func s3CredentialsFromEnv() (map[string]string, error) {
	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	sessionToken := os.Getenv("AWS_SESSION_TOKEN")
	if (accessKey == "") != (secretKey == "") {
		return nil, errors.New("incomplete AWS credentials: both AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must be set (or unset both for public buckets)")
	}
	if accessKey == "" {
		return nil, nil
	}
	env := map[string]string{
		"AWS_ACCESS_KEY_ID":     accessKey,
		"AWS_SECRET_ACCESS_KEY": secretKey,
	}
	if sessionToken != "" {
		env["AWS_SESSION_TOKEN"] = sessionToken
	}
	return env, nil
}

func buildS3MountExecRequest(m s3MountSpec, opts s3MountOptions, env map[string]string) gen.ExecSandboxRequest {
	mountArgs := []string{"mount-s3"}
	if m.ReadOnly {
		mountArgs = append(mountArgs, "--read-only")
	} else {
		mountArgs = append(mountArgs, "--allow-delete", "--allow-overwrite")
	}
	if m.Prefix != "" {
		mountArgs = append(mountArgs, "--prefix", m.Prefix)
	}
	if opts.Endpoint != "" {
		mountArgs = append(mountArgs, "--endpoint-url", opts.Endpoint)
	}
	if opts.Region != "" {
		mountArgs = append(mountArgs, "--region", opts.Region)
	}
	if opts.CacheDir != "" {
		mountArgs = append(mountArgs, "--cache", opts.CacheDir)
	}
	if len(env) == 0 {
		mountArgs = append(mountArgs, "--no-sign-request")
	}
	mountArgs = append(mountArgs, m.Bucket, m.MountPath)

	var cmd []string
	if opts.CacheDir != "" {
		cmd = append([]string{
			"sh", "-c",
			`mkdir -p "$1" "$2" && shift 2 && "$@"`,
			"rsibox-s3-mount",
			m.MountPath,
			opts.CacheDir,
		}, mountArgs...)
	} else {
		cmd = append([]string{
			"sh", "-c",
			`mkdir -p "$1" && shift && "$@"`,
			"rsibox-s3-mount",
			m.MountPath,
		}, mountArgs...)
	}

	timeoutS := 60
	req := gen.ExecSandboxRequest{
		Cmd:      cmd,
		TimeoutS: &timeoutS,
	}
	if len(env) > 0 {
		envCopy := make(map[string]string, len(env))
		for k, v := range env {
			envCopy[k] = v
		}
		req.Env = &envCopy
	}
	return req
}

func mountS3InSandbox(ctx context.Context, c *rsibox.Client, boxID string, mounts []s3MountSpec, opts s3MountOptions, env map[string]string) error {
	for _, m := range mounts {
		req := buildS3MountExecRequest(m, opts, env)
		res, err := c.RunCommand(ctx, boxID, req)
		if err != nil {
			return fmt.Errorf("sandbox %s created, but failed to mount %s at %s: %w", boxID, m.SourceURI(), m.MountPath, err)
		}
		if res.ExitCode != nil && *res.ExitCode != 0 {
			detail := strings.TrimSpace(res.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(res.Stdout)
			}
			if *res.ExitCode == 127 || strings.Contains(detail, "mount-s3: not found") || strings.Contains(detail, "mount-s3: command not found") {
				return fmt.Errorf("sandbox %s created, but mount-s3 is not installed in the sandbox image (cannot mount %s at %s): install Mountpoint for Amazon S3 (mount-s3) in the guest image", boxID, m.SourceURI(), m.MountPath)
			}
			if detail != "" {
				return fmt.Errorf("sandbox %s created, but failed to mount %s at %s (exit %d): %s", boxID, m.SourceURI(), m.MountPath, *res.ExitCode, detail)
			}
			return fmt.Errorf("sandbox %s created, but failed to mount %s at %s (exit %d)", boxID, m.SourceURI(), m.MountPath, *res.ExitCode)
		}
		if res.State != string(gen.Done) && res.ExitCode == nil {
			return fmt.Errorf("sandbox %s created, but mount %s at %s ended in state %q", boxID, m.SourceURI(), m.MountPath, res.State)
		}
	}
	return nil
}
