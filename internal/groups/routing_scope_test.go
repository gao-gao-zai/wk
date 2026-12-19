package groups

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRoutingScopeDeadlineWhileStoreLocked(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := s.ReadRoutingScope(ctx, "", "", "", nil, nil)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("scope error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scope waited past its deadline for the local lock")
	}
}
