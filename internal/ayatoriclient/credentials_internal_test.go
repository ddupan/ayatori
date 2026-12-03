package ayatoriclient

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
)

func TestWaitForIdentity(t *testing.T) {
	identityBackoff = wait.Backoff{Steps: 3, Duration: time.Millisecond}
	noIdentity := fmt.Errorf("fetch JWT-SVID: %w", status.Error(codes.PermissionDenied, "no identity issued"))

	calls := 0
	token, err := waitForIdentity(func(context.Context) (string, error) {
		if calls++; calls < 3 {
			return "", noIdentity
		}
		return "jwt", nil
	})(t.Context())
	if token != "jwt" || err != nil {
		t.Fatalf("identity issued on third try: got %q, %v", token, err)
	}

	calls = 0
	if _, err := waitForIdentity(func(context.Context) (string, error) { calls++; return "", noIdentity })(t.Context()); !errors.Is(err, noIdentity) || calls != 3 {
		t.Fatalf("never issued: got %v after %d calls, want the error after 3", err, calls)
	}

	calls = 0
	other := errors.New("socket missing")
	if _, err := waitForIdentity(func(context.Context) (string, error) { calls++; return "", other })(t.Context()); !errors.Is(err, other) || calls != 1 {
		t.Fatalf("other errors are not retried: got %v after %d calls", err, calls)
	}
}
