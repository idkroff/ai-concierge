package quota

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/memorytest"
)

type switchable struct {
	repo.UsedCallsRepository
	down bool
}

func (s *switchable) GetTodayCount(ctx context.Context, id int64) (uint32, error) {
	if s.down {
		return 0, errors.New("unavailable")
	}
	return s.UsedCallsRepository.GetTodayCount(ctx, id)
}

func TestTC32FallbackLimitAndRecovery(t *testing.T) {
	ctx := t.Context()
	s := &switchable{UsedCallsRepository: memorytest.New().Calls}
	dir := t.TempDir()
	const uid = 4512123456
	open := func() *Ledger {
		l, err := New(s, dir, "test-key")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := open()
	s.down = true
	if l.Registered(uid) {
		t.Fatal("unverified account")
	}
	if _, err := l.Reserve(ctx, uid, 3); err == nil {
		t.Fatal("unverified quota")
	}
	s.down = false
	if err := l.Register(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(ctx, uid, 3); err != nil {
		t.Fatal(err)
	}
	s.down = true
	l = open()
	if !l.Registered(uid) {
		t.Fatal("missing verified flag")
	}
	token, err := l.Reserve(ctx, uid, 3)
	if err != nil || !strings.HasPrefix(token, "local-") {
		t.Fatal(err)
	}
	if err = l.Release(ctx, uid, token); err != nil {
		t.Fatal(err)
	}
	if err = l.Release(ctx, uid, token); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if token, err = l.Reserve(ctx, uid, 3); err != nil || token == "" {
			t.Fatal(err)
		}
	}
	if token, err = l.Reserve(ctx, uid, 3); err != nil || token != "" {
		t.Fatalf("allowed fourth call: %v", err)
	}
	s.down = false
	if n, err := open().GetTodayCount(ctx, uid); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if n, err := s.GetTodayCount(ctx, uid); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if err = l.Reset(ctx, uid); err != nil {
		t.Fatal(err)
	}
	recordBytes, err := os.ReadFile(l.path(uid))
	if err != nil || strings.Contains(string(recordBytes), "4512123456") {
		t.Fatal("raw user ID on disk")
	}
	if err = os.WriteFile(l.path(uid), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if l.Registered(uid) {
		t.Fatal("corrupt local state")
	}
	if _, err = l.Reserve(ctx, uid, 3); err == nil {
		t.Fatal("corrupt ledger accepted")
	}
}

type disruptedReservation struct {
	repo.UsedCallsRepository
	commit, releaseDown bool
}

func (d *disruptedReservation) ReserveToken(ctx context.Context, uid int64, limit uint32, token string) (bool, error) {
	if d.commit {
		if _, err := d.UsedCallsRepository.(tokenReserver).ReserveToken(ctx, uid, limit, token); err != nil {
			return false, err
		}
	}
	return false, errors.New("reservation response unavailable")
}
func (d *disruptedReservation) Release(ctx context.Context, uid int64, token string) error {
	if d.releaseDown {
		return errors.New("release unavailable")
	}
	return d.UsedCallsRepository.Release(ctx, uid, token)
}
func TestTC29ReservationFailureBeforeCallDoesNotConsumeQuota(t *testing.T) {
	for _, commit := range []bool{false, true} {
		for _, releaseDown := range []bool{false, true} {
			ctx := t.Context()
			remote := &disruptedReservation{UsedCallsRepository: memorytest.New().Calls, commit: commit, releaseDown: releaseDown}
			dir := t.TempDir()
			const uid = 1
			l, err := New(remote, dir, "test-key")
			if err != nil {
				t.Fatal(err)
			}
			if err = l.Register(ctx, uid); err != nil {
				t.Fatal(err)
			}
			if token, err := l.Reserve(ctx, uid, 3); err == nil || token != "" {
				t.Fatal("failed transaction allowed a call")
			}
			if releaseDown && l.Registered(uid) {
				t.Fatal("unresolved debit enabled offline calls")
			}
			remote.releaseDown = false
			restored, err := New(remote, dir, "test-key")
			if err != nil {
				t.Fatal(err)
			}
			if count, err := restored.GetTodayCount(ctx, uid); err != nil || count != 0 {
				t.Fatal("unmade call debited", count, err)
			}
			if count, err := remote.GetTodayCount(ctx, uid); err != nil || count != 0 {
				t.Fatal("unmade call charged remotely", count, err)
			}
		}
	}
}
