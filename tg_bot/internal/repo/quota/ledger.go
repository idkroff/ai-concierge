// Package quota maintains a fail-closed, single-replica fallback for the
// current Moscow day. No phone, name, task, preference or transcript is cached.
package quota

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"
)

var ErrUnavailable = errors.New("no verified quota")

type Ledger struct {
	remote repo.UsedCallsRepository
	dir    string
	key    []byte
	locks  [64]sync.Mutex
}

type tokenReserver interface {
	ReserveToken(ctx context.Context, id int64, limit uint32, token string) (bool, error)
}

type record struct {
	Pending    bool
	Day        string
	Count      uint32
	Registered bool
	Dirty      bool
	Token      string
}

func New(remote repo.UsedCallsRepository, dir, key string) (*Ledger, error) {
	if key == "" || !filepath.IsAbs(dir) {
		return nil, ErrUnavailable
	}
	path := filepath.Join(dir, "quota")
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0700); err != nil {
		return nil, err
	}
	return &Ledger{remote: remote, dir: path, key: []byte(key)}, nil
}

func day() string { return time.Now().In(logic.Moscow).Format(time.DateOnly) }
func (l *Ledger) lock(uid int64) func() {
	m := &l.locks[uint64(uid)%uint64(len(l.locks))]
	m.Lock()
	return m.Unlock
}

func (l *Ledger) path(uid int64) string {
	mac := hmac.New(sha256.New, l.key)
	fmt.Fprint(mac, uid)
	return filepath.Join(l.dir, hex.EncodeToString(mac.Sum(nil)))
}

func (l *Ledger) load(uid int64) (record, error) {
	data, err := os.ReadFile(l.path(uid))
	if os.IsNotExist(err) {
		return record{}, nil
	}
	var r record
	if err != nil || json.Unmarshal(data, &r) != nil || r.Day == "" {
		return record{}, ErrUnavailable
	}
	if r.Day != day() {
		return record{}, nil
	}
	return r, nil
}

func (l *Ledger) write(uid int64, r record) error {
	if r.Day != day() {
		return ErrUnavailable
	}
	f, err := os.CreateTemp(l.dir, ".quota-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(r); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), l.path(uid)); err != nil {
		return err
	}
	dir, err := os.Open(l.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Register is only called on a successful, phone-verified YDB profile lookup.
// A new day needs a fresh read of the authoritative count before offline use.
func (l *Ledger) Register(ctx context.Context, uid int64) error {
	defer l.lock(uid)()
	r, err := l.load(uid)
	if err != nil {
		return err
	}
	if r.Registered && !r.Dirty && !r.Pending {
		return nil
	}
	_, _, err = l.reconcile(ctx, uid, r, true)
	return err
}

func (l *Ledger) Registered(uid int64) bool {
	defer l.lock(uid)()
	r, err := l.load(uid)
	return err == nil && r.Registered && !r.Pending
}

func (l *Ledger) reconcile(ctx context.Context, uid int64, r record, register bool) (record, bool, error) {
	today := day()
	if r.Day != "" && r.Day != today {
		return r, false, ErrUnavailable
	}
	c, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	// A pending token never reached the caller. Compensate a committed
	// reservation whose acknowledgement was lost, including after a restart.
	if r.Pending && r.Token != "" {
		if err := l.remote.Release(c, uid, r.Token); err != nil {
			return r, false, err
		}
	}
	n, err := l.remote.GetTodayCount(c, uid)
	if err != nil {
		if !r.Pending && r.Registered && r.Day == day() && ctx.Err() == nil {
			return r, false, nil
		}
		return r, false, err
	}
	if today != day() {
		return r, false, ErrUnavailable
	}
	if r.Dirty && r.Count > n {
		if err = l.remote.EnsureAtLeast(c, uid, r.Count); err != nil {
			return r, false, err
		}
		n = r.Count
	}
	next := record{Day: today, Registered: r.Registered || register, Count: n}
	if next != r {
		err = l.write(uid, next)
	}
	return next, true, err
}

func (l *Ledger) GetTodayCount(ctx context.Context, uid int64) (uint32, error) {
	defer l.lock(uid)()
	r, err := l.load(uid)
	if err != nil {
		return 0, err
	}
	r, _, err = l.reconcile(ctx, uid, r, false)
	return r.Count, err
}

func (l *Ledger) Reserve(ctx context.Context, uid int64, limit uint32) (string, error) {
	defer l.lock(uid)()
	r, err := l.load(uid)
	if err != nil {
		return "", err
	}
	r, online, err := l.reconcile(ctx, uid, r, false)
	if err != nil || r.Count >= limit {
		return "", err
	}
	if !online {
		r.Count++
		r.Dirty = true
		r.Token = "local-" + ulid.Make().String()
		if err = l.write(uid, r); err != nil {
			return "", err
		}
		return r.Token, nil
	}
	// No call may be placed while the local record is pending. In contrast
	// to an offline debit, a pending write must never raise the remote floor.
	r.Pending = true
	keyed, hasKey := l.remote.(tokenReserver)
	if hasKey {
		r.Token = ulid.Make().String()
	} else {
		r.Token = ""
	}
	if err = l.write(uid, r); err != nil {
		return "", err
	}
	token := r.Token
	if hasKey {
		var ok bool
		ok, err = keyed.ReserveToken(ctx, uid, limit, token)
		if !ok {
			token = ""
		}
	} else {
		token, err = l.remote.Reserve(ctx, uid, limit)
	}
	if err != nil {
		// If the database cannot be reached immediately, the journal forces
		// reconciliation before the next debit. Never retry a call implicitly.
		if r.Token != "" {
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1500*time.Millisecond)
			defer cancel()
			if l.remote.Release(rollback, uid, r.Token) == nil {
				r.Token = ""
				r.Pending = false
				if writeErr := l.write(uid, r); writeErr != nil {
					return "", writeErr
				}
			}
		}
		return "", err
	}
	r.Pending = false
	if token == "" {
		r.Count = limit
	} else {
		r.Count++
	}
	r.Token = token
	if err = l.write(uid, r); err != nil {
		return "", err
	}
	return token, nil
}

func (l *Ledger) Release(ctx context.Context, uid int64, token string) error {
	defer l.lock(uid)()
	r, err := l.load(uid)
	if err != nil || token == "" || r.Token != token || r.Count == 0 {
		return err
	}
	if !strings.HasPrefix(token, "local-") {
		r.Pending = true
		if err = l.write(uid, r); err != nil {
			return err
		}
		if err = l.remote.Release(ctx, uid, token); err != nil {
			return err
		}
		r.Pending = false
	}
	r.Count--
	r.Token = ""
	return l.write(uid, r)
}

func (l *Ledger) Reset(ctx context.Context, uid int64) error {
	defer l.lock(uid)()
	if err := l.remote.Reset(ctx, uid); err != nil {
		return err
	}
	return l.write(uid, record{Day: day(), Registered: true})
}

func (l *Ledger) Increment(ctx context.Context, uid int64) error {
	_, err := l.Reserve(ctx, uid, ^uint32(0))
	return err
}

func (l *Ledger) EnsureAtLeast(ctx context.Context, uid int64, floor uint32) error {
	defer l.lock(uid)()
	r, err := l.load(uid)
	if err != nil {
		return err
	}
	r.Day = day()
	r.Count = max(r.Count, floor)
	r.Dirty = true
	if err = l.write(uid, r); err != nil {
		return err
	}
	return l.remote.EnsureAtLeast(ctx, uid, r.Count)
}
