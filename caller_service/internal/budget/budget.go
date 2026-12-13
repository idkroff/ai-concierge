// Package budget reserves spending before any external request. The state
// belongs to a single voice-agent instance on a persistent POSIX volume.
package budget

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Limits struct {
	Probe                                                                                                  bool
	Dir                                                                                                    string
	Numbers                                                                                                string
	DailyCalls, DailyParses, TotalCalls, TotalParses, TotalSearches, TotalSeconds, MaxSeconds, Concurrency int
}

var (
	Phone     = regexp.MustCompile(`^7[3489][0-9]{9}$`)
	request   = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,80}$`)
	ErrDenied = errors.New("звонок или запрос отклонён политикой расходов")
)

const TestNumber = "70000000000"
const ProbeNumber = "70000000001"

func IsTestNumber(s string) bool { return s == TestNumber || s == ProbeNumber }
func ValidNumber(s string) bool  { return IsTestNumber(s) || Phone.MatchString(s) }

func FromEnv() (Limits, error) {
	cfg := Limits{Dir: os.Getenv("CALL_STATE_DIR"), Numbers: os.Getenv("CALL_ALLOWED_NUMBERS"), DailyCalls: 10, DailyParses: 40, TotalCalls: 100, TotalParses: 200, TotalSearches: 30, TotalSeconds: 12000, MaxSeconds: 120, Concurrency: 2}
	switch os.Getenv("SIP_ENABLED") {
	case "", "false":
		if cfg.Numbers != "" && cfg.Numbers != TestNumber {
			return cfg, errors.New("only the loopback number is allowed when SIP_ENABLED=false")
		}
	case "true":
	default:
		return cfg, errors.New("invalid SIP_ENABLED")
	}
	switch os.Getenv("SIP_PROBE_ENABLED") {
	case "", "false":
	case "true":
		if os.Getenv("SIP_ENABLED") != "true" {
			return cfg, errors.New("probe requires SIP_ENABLED")
		}
		cfg.Probe = true
	default:
		return cfg, errors.New("invalid SIP_PROBE_ENABLED")
	}
	if cfg.Dir == "" {
		cfg.Dir = "/var/lib/concierge"
	}
	for key, dst := range map[string]*int{"CALL_DAILY_LIMIT": &cfg.DailyCalls, "PARSE_DAILY_LIMIT": &cfg.DailyParses, "CALL_TOTAL_LIMIT": &cfg.TotalCalls, "PARSE_TOTAL_LIMIT": &cfg.TotalParses, "SEARCH_TOTAL_LIMIT": &cfg.TotalSearches, "REALTIME_TOTAL_SECONDS": &cfg.TotalSeconds, "CALL_MAX_SECONDS": &cfg.MaxSeconds, "CALL_MAX_CONCURRENT": &cfg.Concurrency} {
		if raw, ok := os.LookupEnv(key); ok {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > 10000000 {
				return cfg, fmt.Errorf("invalid %s", key)
			}
			*dst = n
		}
	}
	if cfg.MaxSeconds < 1 || cfg.MaxSeconds > 300 || cfg.Concurrency > 10 {
		return cfg, errors.New("invalid call duration or concurrency")
	}
	if cfg.Numbers != "" && cfg.Numbers != "*" {
		for _, n := range strings.Split(cfg.Numbers, ",") {
			if !ValidNumber(n) || n == ProbeNumber && !cfg.Probe {
				return cfg, errors.New("invalid CALL_ALLOWED_NUMBERS")
			}
		}
	}
	return cfg, nil
}

type ledger struct {
	Day                                         string
	Calls, Parses, AllParses, Searches, Seconds int
	IDs                                         map[string]bool
}

type Guard struct {
	testBusy bool
	mu       sync.Mutex
	cfg      Limits
	lock     *os.File
	active   int
}

func Open(cfg Limits) (*Guard, error) {
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cfg.Dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	g := &Guard{cfg: cfg, lock: f}
	// A missing ledger is valid only on initial setup.
	if stat, e := f.Stat(); e == nil && stat.Size() == 0 {
		if _, e = os.Stat(g.path()); os.IsNotExist(e) {
			err = g.save(ledger{IDs: make(map[string]bool)})
		}
		if err == nil {
			_, err = f.WriteString("initialized\n")
		}
		if err == nil {
			err = f.Sync()
		}
	}
	if err == nil {
		_, err = g.load()
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return g, nil
}
func (g *Guard) Close() error { return g.lock.Close() }
func (g *Guard) path() string { return filepath.Join(g.cfg.Dir, "budget.json") }
func (g *Guard) load() (ledger, error) {
	var s ledger
	b, e := os.ReadFile(g.path())
	if e != nil {
		return s, e
	}
	if json.Unmarshal(b, &s) != nil || s.IDs == nil {
		return s, errors.New("invalid budget state")
	}
	day := time.Now().In(time.FixedZone("MSK", 10800)).Format("2006-01-02")
	if day > s.Day {
		s.Day = day
		s.Calls = 0
		s.Parses = 0
	}
	return s, nil
}
func (g *Guard) save(s ledger) error {
	path := g.path()
	f, e := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	e = json.NewEncoder(f).Encode(s)
	if e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(path+".tmp", path)
	}
	if e != nil {
		return e
	}
	dir, e := os.Open(g.cfg.Dir)
	if e != nil {
		return e
	}
	defer dir.Close()
	return dir.Sync()
}

func (g *Guard) Parse() error  { return g.charge(false) }
func (g *Guard) Search() error { return g.charge(true) }
func (g *Guard) charge(search bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	s, e := g.load()
	if e != nil {
		return e
	}
	if search {
		if s.Searches >= g.cfg.TotalSearches {
			return ErrDenied
		}
		s.Searches++
	} else {
		if s.Parses >= g.cfg.DailyParses || s.AllParses >= g.cfg.TotalParses {
			return ErrDenied
		}
		s.Parses++
		s.AllParses++
	}
	return g.save(s)
}

func (g *Guard) Reserve(id, number string) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.cfg
	test := IsTestNumber(number)
	if test && g.testBusy {
		return nil, ErrDenied
	}
	if number == ProbeNumber && !c.Probe || !request.MatchString(id) || !ValidNumber(number) || (c.Numbers != "*" && !strings.Contains(","+c.Numbers+",", ","+number+",")) || g.active >= c.Concurrency {
		return nil, ErrDenied
	}
	s, e := g.load()
	if e != nil {
		return nil, e
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	if s.IDs[key] || s.Calls >= c.DailyCalls || len(s.IDs) >= c.TotalCalls || s.Seconds+c.MaxSeconds > c.TotalSeconds {
		return nil, ErrDenied
	}
	s.IDs[key] = true
	s.Calls++
	s.Seconds += c.MaxSeconds
	if e = g.save(s); e != nil {
		return nil, e
	}
	g.active++
	if test {
		g.testBusy = true
	}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.active--
		if test {
			g.testBusy = false
		}
	}), nil
}
