package groups

import (
	"context"
	"errors"
	"slices"
	"time"
)

var ErrAuthority = errors.New("group storage unavailable")

// RoutingMembership captures the selected account's traffic attribution
// from the same revision as a successful permission check.
type RoutingMembership struct {
	UID    string
	Groups []string
}

// ReadRoutingScope loads one current revision and resolves the key grant and
// account membership together. A non-nil selection restricts a playground
// request to its already selected accounts and retains the legacy default for
// unregistered accounts. Group keys only admit explicitly registered accounts.
func (s *Store) ReadRoutingScope(ctx context.Context, token, keyID, group string, selection map[string]bool, member *RoutingMembership) ([]string, map[string]bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	providers, accounts, err := s.readRoutingScope(readCtx, token, keyID, group, selection, member)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if readCtx.Err() != nil {
		return nil, nil, ErrAuthority
	}
	return providers, accounts, err
}

func (s *Store) readRoutingScope(ctx context.Context, token, keyID, group string, selection map[string]bool, member *RoutingMembership) ([]string, map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// Legacy readers and writers can hold the local lock while waiting for
	// the shared authority. Honor the request deadline during that wait too.
	if !s.mu.TryLock() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for !s.mu.TryLock() {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-ticker.C:
			}
		}
	}
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := s.reloadSharedLocked(ctx); err != nil {
		return nil, nil, ErrAuthority
	}
	var grants []string
	if keyID != "" {
		key, err := s.lookupKeyLocked(token)
		if err != nil || key.ID != keyID || key.Group != group {
			return nil, nil, ErrNotFound
		}
		grants = key.Providers
	}
	if member != nil && member.UID != "" {
		member.Groups = s.accountGroupsLocked(member.UID)
	}
	if selection != nil {
		out := make(map[string]bool, len(selection))
		for uid, allowed := range selection {
			if allowed && (group == "" || slices.Contains(s.accountGroupsLocked(uid), group)) {
				out[uid] = true
			}
		}
		return grants, out, nil
	}
	if group != "" {
		return grants, s.accountsInGroupLocked(group), nil
	}
	return grants, nil, nil
}
