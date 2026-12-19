package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/provider"
)

type workBuddyScopeAuthority struct {
	raw     json.RawMessage
	updates int
	fail    error
	wait    bool
}

func (a *workBuddyScopeAuthority) Update(ctx context.Context, _ string, change func(json.RawMessage) (json.RawMessage, error)) error {
	a.updates++
	if a.wait {
		<-ctx.Done()
		return ctx.Err()
	}
	if a.fail != nil {
		return a.fail
	}
	next, err := change(a.raw)
	if err == nil {
		a.raw = next
	}
	return err
}

func (a *workBuddyScopeAuthority) View(context.Context, string) (json.RawMessage, error) {
	return nil, errors.New("fixture requires the same transaction as group writes")
}

func TestWorkBuddyScopeRechecksSharedGrantAndMembershipOnce(t *testing.T) {
	dir := t.TempDir()
	owner, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	authority := &workBuddyScopeAuthority{}
	owner.SetSharedAuthority(authority, true)
	for _, group := range []string{"vip", "other"} {
		if err := owner.Create(group); err != nil {
			t.Fatal(err)
		}
	}
	key, err := owner.CreateKey("test", "vip")
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.SetAccountGroups("member", []string{"vip"}); err != nil {
		t.Fatal(err)
	}
	replica, err := groups.NewShared(dir, authority, false)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: Config{Groups: replica}}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	scope, ok := h.resolveScope(r)
	if !ok {
		t.Fatal("fixture key did not authenticate")
	}
	r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
	check := func(ctx context.Context, want map[string]bool, wantErr error) {
		t.Helper()
		before := authority.updates
		got, err := h.workBuddyScopeContext(ctx, r)
		if (got == nil) != (want == nil) || !maps.Equal(got, want) || !errors.Is(err, wantErr) {
			t.Fatalf("scope accounts = %v, error = %v, want %v, %v", got, err, want, wantErr)
		}
		if reads := authority.updates - before; reads != 1 {
			t.Fatalf("scope acquired the shared authority %d times", reads)
		}
	}
	check(r.Context(), map[string]bool{"member": true}, nil)
	before := authority.updates
	member := groups.RoutingMembership{UID: "member"}
	if _, err := h.workBuddyScopeWithMembership(r.Context(), r, &member); err != nil || len(member.Groups) != 1 || member.Groups[0] != "vip" || authority.updates != before+1 {
		t.Fatal("could not obtain traffic attribution from the authorization revision")
	}
	if err := owner.SetAccountGroups("member", []string{"other"}); err != nil {
		t.Fatal(err)
	}
	check(r.Context(), map[string]bool{}, nil)
	grants := []string{provider.CodeArts}
	if err := owner.UpdateKeyWithProviders(key.ID, key.Name, "vip", &grants); err != nil {
		t.Fatal(err)
	}
	check(r.Context(), nil, pool.ErrRouteScopeRevoked)
	grants = []string{provider.WorkBuddy}
	if err := owner.UpdateKeyWithProviders(key.ID, key.Name, "other", &grants); err != nil {
		t.Fatal(err)
	}
	check(r.Context(), nil, pool.ErrRouteScopeRevoked)
	if err := owner.UpdateKey(key.ID, key.Name, "vip"); err != nil {
		t.Fatal(err)
	}

	authority.fail = errors.New("synthetic private storage details")
	check(r.Context(), nil, groups.ErrAuthority)
	authority.fail = nil
	authority.wait = true
	ctx, cancel := context.WithTimeout(r.Context(), 150*time.Millisecond)
	defer cancel()
	check(ctx, nil, context.DeadlineExceeded)
	authority.wait = false

	if err := owner.DeleteKey(key.ID); err != nil {
		t.Fatal(err)
	}
	check(r.Context(), nil, pool.ErrRouteScopeRevoked)
}

func TestWorkBuddyScopePreservesAdminAndPlaygroundMembership(t *testing.T) {
	dir := t.TempDir()
	store, err := groups.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetAccountGroups("explicit-empty", []string{}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAccountGroups("another", []string{groups.DefaultGroup}); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.CreateKey("legacy", groups.DefaultGroup)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateKey(legacy.ID, legacy.Name, ""); err != nil {
		t.Fatal(err)
	}
	groupKey, err := store.CreateKey("default group key", groups.DefaultGroup)
	if err != nil {
		t.Fatal(err)
	}
	authority := &workBuddyScopeAuthority{}
	store.SetSharedAuthority(authority, true)
	h := &Handler{
		cfg: Config{
			APIKey: "test-admin",
			Groups: store,
			Pool:   testPoolWith(&auth.Auth{UID: "unregistered"}, &auth.Auth{UID: "explicit-empty"}, &auth.Auth{UID: "another"}),
		},
		sessions: map[string]time.Time{sessionDigest("test-session"): time.Now().Add(time.Hour)},
	}
	for _, tt := range []struct {
		name, token, cookie string
		scope               requestScope
		want                map[string]bool
		wantErr             error
	}{
		{name: "global admin", token: "test-admin", scope: requestScope{kind: "admin", adminKey: true}},
		{name: "legacy unbound key", token: legacy.Key, scope: requestScope{kind: "admin", keyID: legacy.ID}},
		{name: "frontend admin", cookie: "test-session", scope: requestScope{kind: "admin"}},
		{
			name: "group key uses explicit memberships", token: groupKey.Key,
			scope: requestScope{kind: "group", group: groups.DefaultGroup, keyID: groupKey.ID},
			want:  map[string]bool{"another": true},
		},
		{
			name: "group key identity mismatch", token: groupKey.Key,
			scope:   requestScope{kind: "group", group: groups.DefaultGroup, keyID: legacy.ID},
			wantErr: pool.ErrRouteScopeRevoked,
		},
		{
			name: "playground selection", token: "test-admin",
			scope: requestScope{
				kind: "playground", adminKey: true, group: groups.DefaultGroup,
				selection: map[string]bool{"unregistered": true, "explicit-empty": true, "another": false, "missing": true},
			},
			want: map[string]bool{"unregistered": true},
		},
		{
			name: "playground explicit account", cookie: "test-session",
			scope: requestScope{
				kind: "playground", group: groups.DefaultGroup, accountUID: "explicit-empty",
				selection: map[string]bool{"unregistered": true, "explicit-empty": true, "another": true},
			},
			want: map[string]bool{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			if tt.token != "" {
				r.Header.Set("Authorization", "Bearer "+tt.token)
			}
			if tt.cookie != "" {
				r.AddCookie(&http.Cookie{Name: "wb2api_frontend", Value: tt.cookie})
			}
			r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, tt.scope))
			before := authority.updates
			got, err := h.workBuddyScopeContext(r.Context(), r)
			if !errors.Is(err, tt.wantErr) || (got == nil) != (tt.want == nil) || !maps.Equal(got, tt.want) {
				t.Fatalf("scope accounts = %v, error = %v, want %v, %v", got, err, tt.want, tt.wantErr)
			}
			if reads := authority.updates - before; reads != 1 {
				t.Fatalf("scope acquired the shared authority %d times", reads)
			}
		})
	}
}
