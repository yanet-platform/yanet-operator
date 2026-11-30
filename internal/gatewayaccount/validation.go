// Package gatewayaccount validates account data without Kubernetes dependencies.
package gatewayaccount

import (
	"fmt"
	"regexp"
	"sync"
)

// The image entrypoint imports this package even when it only forwards a command.
var methodPattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^/[A-Za-z0-9_.*]+/[A-Za-z0-9_*]+$`)
})
var usernamePattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.@-]{0,127}$`)
})

// ValidUsername identifies a local login, never a workload URI.
func ValidUsername(username string) bool {
	return usernamePattern().MatchString(username)
}

// ValidatePermissions accepts full gRPC paths with optional '*' globs.
func ValidatePermissions(permissions []string) error {
	if len(permissions) > 128 {
		return fmt.Errorf("gatewayPermissions accepts at most 128 method patterns")
	}
	for _, permission := range permissions {
		if len(permission) > 256 || !methodPattern().MatchString(permission) {
			return fmt.Errorf("invalid gateway permission %q: use /service/method with optional '*' globs", permission)
		}
	}
	return nil
}
