package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	Public                                                            bool
	TelegramProxyURL                                                  *url.URL
	StateDir, TelegramAPIURL, TelegramLocalPort                       string
	AccessCode                                                        string
	BotToken, CallerServiceURL, CallerAuthToken, YDBDSN, YDBSAKeyFile string
	MemoryEnabled                                                     bool
	AllowedUsers, AdminUsers                                          map[int64]bool
	APIKey, FolderID, BaseURL, ModelURI, EmbModelURI                  string
	LLMTimeout, YDBTimeout, Debounce                                  time.Duration
	Shards, Queue                                                     int
	Threshold                                                         float64
}

func ids(name string) (map[int64]bool, error) {
	raw := os.Getenv(name)
	out := map[int64]bool{}
	if raw == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid %s", name)
		}
		out[id] = true
	}
	return out, nil
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

var invitationCode = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func Load() (*Config, error) {
	_ = godotenv.Load()
	c := &Config{
		StateDir:          os.Getenv("TG_STATE_DIR"),
		TelegramAPIURL:    strings.TrimRight(os.Getenv("TELEGRAM_API_URL"), "/"),
		TelegramLocalPort: os.Getenv("TELEGRAM_LOCAL_PORT"),
		AccessCode:        os.Getenv("BOT_ACCESS_CODE"),
		BotToken:          os.Getenv("BOT_TOKEN"),
		CallerServiceURL:  strings.TrimRight(env("CALLER_SERVICE_URL", "http://localhost:8080"), "/"),
		CallerAuthToken:   os.Getenv("CALLER_AUTH_TOKEN"),
		YDBDSN:            os.Getenv("YDB_DSN"),
		YDBSAKeyFile:      env("YDB_SA_KEY_FILE", "metadata"),
		APIKey:            os.Getenv("YC_API_KEY"),
		FolderID:          os.Getenv("YC_FOLDER_ID"),
		BaseURL:           env("LLM_BASE_URL", "https://ai.api.cloud.yandex.net/v1"),
		ModelURI:          os.Getenv("LLM_MODEL_URI"),
		EmbModelURI:       os.Getenv("EMB_MODEL_URI"),
	}
	var err error
	c.MemoryEnabled, err = strconv.ParseBool(env("MEMORY_ENABLED", "true"))
	if err != nil {
		return nil, fmt.Errorf("invalid MEMORY_ENABLED")
	}
	required := []string{"BOT_TOKEN", "YDB_DSN", "CALLER_AUTH_TOKEN"}
	if c.MemoryEnabled {
		required = append(required, "YC_API_KEY", "YC_FOLDER_ID")
	}
	for _, key := range required {
		if strings.TrimSpace(os.Getenv(key)) == "" {
			return nil, fmt.Errorf("%s is required", key)
		}
	}
	if raw := os.Getenv("TELEGRAM_PROXY_URL"); raw != "" {
		proxy, err := url.Parse(raw)
		if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "http" && proxy.Scheme != "https") || proxy.Path != "" && proxy.Path != "/" || proxy.RawQuery != "" || proxy.ForceQuery || proxy.Fragment != "" || c.TelegramLocalPort != "" || os.Getenv("TELEGRAM_API_URL") != "" {
			return nil, fmt.Errorf("invalid or conflicting Telegram proxy configuration")
		}
		port, err := strconv.ParseUint(proxy.Port(), 10, 16)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("invalid Telegram proxy port")
		}
		if proxy.User != nil {
			password, ok := proxy.User.Password()
			if !ok || password == "" || proxy.User.Username() == "" {
				return nil, fmt.Errorf("invalid Telegram proxy credentials")
			}
		}
		c.TelegramProxyURL = proxy
	}
	if c.TelegramLocalPort != "" {
		port, err := strconv.ParseUint(c.TelegramLocalPort, 10, 16)
		if err != nil || port == 0 || strconv.FormatUint(port, 10) != c.TelegramLocalPort || os.Getenv("TELEGRAM_API_URL") != "" {
			return nil, fmt.Errorf("TELEGRAM_LOCAL_PORT must be 1..65535 and cannot be combined with TELEGRAM_API_URL")
		}
	}
	if c.TelegramAPIURL != "" {
		u, err := url.Parse(c.TelegramAPIURL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !(u.Scheme == "http" || u.Scheme == "https") {
			return nil, fmt.Errorf("invalid TELEGRAM_API_URL")
		}
	}
	u, err := url.Parse(c.CallerServiceURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !(u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "ws" || u.Scheme == "wss") {
		return nil, fmt.Errorf("invalid CALLER_SERVICE_URL")
	}
	if c.AllowedUsers, err = ids("BOT_ALLOWED_USERS"); err != nil {
		return nil, err
	}
	switch os.Getenv("BOT_PUBLIC") {
	case "", "false":
		if len(c.AllowedUsers) == 0 && c.AccessCode == "" {
			return nil, fmt.Errorf("private bot requires BOT_ALLOWED_USERS or BOT_ACCESS_CODE")
		}
	case "true":
		if len(c.AllowedUsers) != 0 || c.AccessCode != "" {
			return nil, fmt.Errorf("BOT_PUBLIC conflicts with private access settings")
		}
		c.Public = true
	default:
		return nil, fmt.Errorf("BOT_PUBLIC must be true or false")
	}
	if c.AccessCode != "" && (!invitationCode.MatchString(c.AccessCode) || !filepath.IsAbs(c.StateDir)) {
		return nil, fmt.Errorf("invalid BOT_ACCESS_CODE or missing absolute TG_STATE_DIR")
	}
	if c.AdminUsers, err = ids("BOT_ADMIN_USERS"); err != nil {
		return nil, err
	}
	if c.LLMTimeout, err = time.ParseDuration(env("MEMORY_LLM_TIMEOUT", "5s")); err != nil || c.LLMTimeout <= 0 {
		return nil, fmt.Errorf("invalid MEMORY_LLM_TIMEOUT")
	}
	if c.YDBTimeout, err = time.ParseDuration(env("MEMORY_YDB_TIMEOUT", "2s")); err != nil || c.YDBTimeout <= 0 {
		return nil, fmt.Errorf("invalid MEMORY_YDB_TIMEOUT")
	}
	if c.Debounce, err = time.ParseDuration(env("EXTRACTOR_DEBOUNCE", "2s")); err != nil || c.Debounce < 0 {
		return nil, fmt.Errorf("invalid EXTRACTOR_DEBOUNCE")
	}
	if c.Shards, err = strconv.Atoi(env("EXTRACTOR_SHARDS", "4")); err != nil || c.Shards < 1 || c.Shards > 128 {
		return nil, fmt.Errorf("invalid EXTRACTOR_SHARDS")
	}
	if c.Queue, err = strconv.Atoi(env("EXTRACTOR_QUEUE", "256")); err != nil || c.Queue < 1 || c.Queue > 10000 {
		return nil, fmt.Errorf("invalid EXTRACTOR_QUEUE")
	}
	if c.Threshold, err = strconv.ParseFloat(env("DEDUP_COS_THRESHOLD", "0.90"), 64); err != nil || math.IsNaN(c.Threshold) || c.Threshold <= 0 || c.Threshold > 1 {
		return nil, fmt.Errorf("invalid DEDUP_COS_THRESHOLD")
	}
	return c, nil
}
