package credentials_test

import (
	"context"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yanet-platform/yanet-operator/internal/credentials"
)

func TestPersistedFIFOIsRejectedWithoutBlocking(t *testing.T) {
	for _, mode := range []string{"--once", "--check-projection"} {
		t.Run("policy/"+mode, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), credentials.PolicyBundleKey)
			destination := t.TempDir()
			write(t, source, []byte(`{"accounts":[]}`))
			ctx := t.Context()
			assertFIFORejected(t, filepath.Join(destination, "identities.yaml"), func() error {
				return credentials.RunPolicy(ctx, []string{"--source=" + source, "--destination=" + destination, mode})
			})
		})
	}
	t.Run("installed PEM in writer readiness", func(t *testing.T) {
		f := newPublicationFixture(t)
		if _, err := f.publish(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(f.destination, "current", "tls.crt")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		assertFIFORejected(t, path, func() error {
			return credentials.Run(ctx, []string{"--check", "--writer-readiness", "--uri=" + f.identity.URI,
				"--usage=" + f.identity.Usage, "--destination=" + f.destination, "--trust=" + f.trust})
		})
	})
}

func assertFIFORejected(t *testing.T, path string, run func() error) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), filepath.Base(path)) {
			t.Fatalf("expected a non-regular file error for %s, got %v", path, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for rejection of FIFO %s", path)
	}
}

func TestCredentialSyncSkipsPublicationWhenAlreadyCanceled(t *testing.T) {
	f := newPublicationFixture(t)
	now := time.Now()
	a := newAuthorityAt(t, now, nil)
	cert, key := a.leaf(t, 51, func(c *x509.Certificate) {
		c.NotBefore, c.NotAfter = now.Add(-time.Hour), now.Add(time.Hour)
		serverEKU(c)
	})
	project(t, f.source, "valid-now", cert, key)
	write(t, f.trust, a.pem)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	args := []string{"--source=" + f.source, "--destination=" + f.destination, "--trust=" + f.trust,
		"--uri=" + f.identity.URI, "--usage=" + f.identity.Usage}
	if err := credentials.Run(ctx, args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(f.destination, "current")); !os.IsNotExist(err) {
		t.Fatalf("canceled sync touched current: %v", err)
	}
}
