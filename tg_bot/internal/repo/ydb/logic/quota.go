// Package logic holds storage invariants shared by the transactional YDB adapter
// and its offline test implementation.
package logic

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf8"
)

var Moscow = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		panic(err)
	}
	return loc
}()

func ID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type Quota struct {
	Count  uint32
	Date   time.Time
	Tokens []string
}

func (q Quota) Today(now time.Time) Quota {
	if q.Date.IsZero() || q.Date.In(Moscow).YearDay() != now.In(Moscow).YearDay() || q.Date.In(Moscow).Year() != now.In(Moscow).Year() {
		return Quota{Date: now}
	}
	return q
}

func CheckToken(token string) error {
	if len(token) > 128 || strings.TrimSpace(token) == "" || !utf8.ValidString(token) {
		return errors.New("invalid call reservation token")
	}
	return nil
}

func (q *Quota) Reserve(limit uint32, token string) bool {
	if token != "" && slices.Contains(q.Tokens, token) {
		return true
	}
	if q.Count >= limit || q.Count == math.MaxUint32 {
		return false
	}
	q.Count++
	if token != "" {
		q.Tokens = append(q.Tokens, token)
	}
	return true
}

func (q *Quota) Release(token string) bool {
	i := slices.Index(q.Tokens, token)
	if i < 0 || token == "" || q.Count == 0 {
		return false
	}
	q.Tokens = slices.Delete(q.Tokens, i, i+1)
	q.Count--
	return true
}
