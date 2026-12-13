package bot

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"tg_bot/config"
	"tg_bot/internal/repo/memorytest"
)

func inviteHandler(t *testing.T, dir, code string) *Handler {
	t.Helper()
	return NewHandler(t.Context(), &config.Config{AccessCode: code, StateDir: dir, BotToken: "synthetic-bot-token"}, memorytest.New(), nil, nil)
}

func TestInviteRestartAndRotation(t *testing.T) {
	dir := t.TempDir()
	const oldCode = "synthetic-fake-first-invitation"
	const owner int64 = 5872347129
	first := inviteHandler(t, dir, oldCode)
	if first.allowed(owner, "wrong") || first.allowed(owner, "") {
		t.Fatal("unredeemed code granted access")
	}
	if !first.allowed(owner, oldCode) || !first.allowed(owner, "") {
		t.Fatal("valid owner denied")
	}
	second := inviteHandler(t, dir, oldCode)
	if !second.allowed(owner, "") || second.allowed(owner+1, oldCode) {
		t.Fatal("owner changed on restart")
	}
	path := invitationPath(first.cfg)
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 32 {
		t.Fatal("invalid binding record")
	}
	for _, secret := range []string{oldCode, first.cfg.BotToken, strconv.FormatInt(owner, 10)} {
		if strings.Contains(filepath.Base(path), secret) || bytes.Contains(data, []byte(secret)) {
			t.Fatal("raw credential or identifier on disk")
		}
	}
	for _, name := range []string{path, filepath.Dir(path)} {
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatal("insecure file permissions")
		}
	}
	next := inviteHandler(t, dir, "synthetic-fake-next-invitation")
	if next.allowed(owner, "") || next.allowed(owner, oldCode) || !next.allowed(owner+1, next.cfg.AccessCode) || next.allowed(owner, next.cfg.AccessCode) {
		t.Fatal("rotation did not separate invitations")
	}
	if second.allowed(owner+1, oldCode) {
		t.Fatal("retired invitation was reset")
	}
}
func TestInviteConcurrentHandlers(t *testing.T) {
	dir := t.TempDir()
	const code = "concurrent-synthetic-invitation"
	clients := []*Handler{inviteHandler(t, dir, code), inviteHandler(t, dir, code)}
	start := make(chan struct{})
	won := make(chan int64, 32)
	var wg sync.WaitGroup
	for i := range cap(won) {
		wg.Go(func() {
			<-start
			uid := int64(100 + i)
			if clients[i%len(clients)].allowed(uid, code) {
				won <- uid
			}
		})
	}
	close(start)
	wg.Wait()
	if len(won) != 1 {
		t.Fatal("expected exactly one owner")
	}
	uid := <-won
	for _, h := range clients {
		if !h.allowed(uid, "") {
			t.Fatal("handlers did not converge")
		}
	}
}
func TestInviteFailClosed(t *testing.T) {
	for _, test := range []string{"corrupt", "permissions", "symlink", "unavailable"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			h := inviteHandler(t, dir, "synthetic-closed")
			path := invitationPath(h.cfg)
			if err := CheckInviteStore(h.cfg); err != nil {
				t.Fatal(err)
			}
			var err error
			switch test {
			case "corrupt":
				err = os.WriteFile(path, []byte("incomplete"), 0600)
			case "permissions":
				err = os.Chmod(filepath.Dir(path), 0755)
			case "symlink":
				err = os.Symlink(filepath.Join(dir, "other"), path)
			case "unavailable":
				h.cfg.StateDir = filepath.Join(dir, "file")
				err = os.WriteFile(h.cfg.StateDir, []byte("not a directory"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if CheckInviteStore(h.cfg) == nil || h.allowed(1, h.cfg.AccessCode) {
				t.Fatal("unsafe store granted access")
			}
		})
	}
}
