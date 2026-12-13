package bot

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"tg_bot/config"
)

var errUnsafeInvite = errors.New("invalid invitation state")

// Separate HMAC domains prevent the filename from identifying the owner.
// A new random invitation selects a different file. Previously redeemed codes
// stay spent even if an old deployment is restarted with its old configuration.
func inviteTag(code, domain string, uid int64) []byte {
	mac := hmac.New(sha256.New, []byte(code))
	mac.Write([]byte(domain))
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(uid))
	mac.Write(buf[:])
	return mac.Sum(nil)
}
func invitationPath(cfg *config.Config) string {
	return filepath.Join(cfg.StateDir, "invitations", hex.EncodeToString(inviteTag(cfg.AccessCode, "invite:v1", 0)))
}
func readOwner(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != sha256.Size {
		return nil, errUnsafeInvite
	}
	return os.ReadFile(path)
}

// CheckInviteStore also runs before Telegram initialization. Refuse to treat
// unreadable or damaged state as an unclaimed invitation.
func CheckInviteStore(cfg *config.Config) error {
	if cfg.AccessCode == "" {
		return nil
	}
	if !filepath.IsAbs(cfg.StateDir) {
		return errUnsafeInvite
	}
	path := invitationPath(cfg)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errUnsafeInvite
	}
	_, err = readOwner(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Publish a fully written file with create-if-absent semantics across processes.
// On contention each contender loads the same winner. No overwrite is allowed.
func claimInvite(path string, tag []byte) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".claim-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(tag); err == nil {
		err = file.Sync()
	}
	if e := file.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (h *Handler) allowed(uid int64, code string) bool {
	if uid <= 0 {
		return false
	}
	cfg := h.cfg
	if cfg.AllowedUsers[uid] {
		return true
	}
	if cfg.AccessCode == "" {
		// Protocol tests construct handlers directly, without a runtime bot token.
		return len(cfg.AllowedUsers) == 0 && (cfg.Public || cfg.BotToken == "" && cfg.StateDir == "")
	}
	got, want := sha256.Sum256([]byte(code)), sha256.Sum256([]byte(cfg.AccessCode))
	valid := subtle.ConstantTimeCompare(got[:], want[:]) == 1
	if cfg.StateDir == "" {
		// No production configuration permits a volatile invitation.
		return cfg.BotToken == "" && (h.invited.Load() == uid || valid && (h.invited.CompareAndSwap(0, uid) || h.invited.Load() == uid))
	}
	if err := CheckInviteStore(cfg); err != nil {
		return false
	}
	path := invitationPath(cfg)
	expected := inviteTag(cfg.AccessCode, "owner:v1", uid)
	owner, err := readOwner(path)
	if errors.Is(err, os.ErrNotExist) && valid {
		if claimInvite(path, expected) != nil {
			return false
		}
		owner, err = readOwner(path)
	}
	return err == nil && hmac.Equal(owner, expected)
}
