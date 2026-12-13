// Package orgsearch резолвит телефон организации по свободному названию
// через Yandex Cloud Search API v2 (генеративный поиск).
package orgsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const genSearchURL = "https://searchapi.api.cloud.yandex.net/v2/gen/search"

// Search API v2 лимитирует genSearchRequestsPerSecond = 1 — при 429/5xx/пустом
// ответе делаем ограниченный ретрай с паузой.
const (
	maxAttempts  = 3
	retryBackoff = 1500 * time.Millisecond
)

var defaultSites = []string{"yandex.ru", "2gis.ru", "zoon.ru", "orgpage.ru", "spr.ru"}

// SitesFromEnv: список источников из ORG_SEARCH_SITES (через запятую) либо defaultSites.
func SitesFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("ORG_SEARCH_SITES"))
	if raw == "" {
		return defaultSites
	}
	var sites []string
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			sites = append(sites, s)
		}
	}
	if len(sites) == 0 {
		return defaultSites
	}
	return sites
}

type Result struct {
	Address     string
	Phone       string
	DisplayName string
	IsHotline   bool
}

type Resolver struct {
	Reserve  func() error
	apiKey   string
	folderID string
	sites    []string
	client   *http.Client
}

func New(apiKey, folderID string, sites []string) *Resolver {
	if len(sites) == 0 {
		sites = defaultSites
	}
	return &Resolver{
		apiKey:   apiKey,
		folderID: folderID,
		sites:    sites,
		client:   &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

type genRequest struct {
	Messages    []genMessage `json:"messages"`
	FolderID    string       `json:"folderId"`
	FixMisspell bool         `json:"fixMisspell"`
	Site        *siteFilter  `json:"site,omitempty"`
}

type siteFilter struct {
	Site []string `json:"site"`
}

type genMessage struct {
	Content string `json:"content"`
	Role    string `json:"role"`
}

// элемент массива-ответа Search API v2 (стрим кумулятивных чанков)
type genChunk struct {
	Message struct {
		Content string `json:"content"`
		Role    string `json:"role"`
	} `json:"message"`
}

var (
	rePhone  = regexp.MustCompile(`(?:\+7|\b[78])[\p{Zs}\t\p{Pd}(]*\d{3}[\p{Zs}\t\p{Pd})]*\d{3}[\p{Zs}\t\p{Pd}]*\d{2}[\p{Zs}\t\p{Pd}]*\d{2}\b`)
	nonDigit = regexp.MustCompile(`\D`)
	reCite   = regexp.MustCompile(`\[\d+\]`)
)

func (r *Resolver) Resolve(ctx context.Context, query string) (*Result, error) {
	answer, err := r.search(ctx, query+". Найди телефон этого филиала. Если известен точный адрес, добавь отдельную строку «Адрес: ...».")
	if err != nil {
		return nil, err
	}
	return parseContact(answer)
}

func parseContact(answer string) (*Result, error) {
	// Search returns Markdown, including escaped plus signs and non-breaking
	// spaces. Never guess which of several different branches was intended.
	answer = strings.NewReplacer(`\+`, "+", `\(`, "(", `\)`, ")", `\-`, "-").Replace(answer)
	matches := rePhone.FindAllString(answer, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("телефон организации не найден")
	}
	phoneMatch := matches[0]
	phone := normalize(phoneMatch)
	for _, other := range matches[1:] {
		if normalize(other) != phone {
			return nil, fmt.Errorf("несколько номеров, уточните адрес филиала")
		}
	}
	return &Result{
		Address:     extractAddress(answer),
		Phone:       phone,
		DisplayName: describe(answer, phoneMatch),
		IsHotline:   isHotline(phone),
	}, nil
}

func (r *Resolver) search(ctx context.Context, query string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(retryBackoff):
			}
		}

		if err := ctx.Err(); err != nil {
			return "", err
		}
		if r.Reserve == nil {
			return "", fmt.Errorf("search budget unavailable")
		}
		if err := r.Reserve(); err != nil {
			return "", err
		}
		content, status, err := r.doSearch(ctx, query)
		switch {
		case err != nil:
			lastErr = err
		case status == http.StatusTooManyRequests || status >= 500:
			lastErr = fmt.Errorf("search API status %d (rate limit / server)", status)
		case status != http.StatusOK:
			return "", fmt.Errorf("search API unexpected status: %d", status)
		case content == "":
			lastErr = fmt.Errorf("search API вернул пустой ответ")
		default:
			return content, nil
		}
	}
	return "", fmt.Errorf("search не удался после %d попыток: %w", maxAttempts, lastErr)
}

func (r *Resolver) doSearch(ctx context.Context, query string) (content string, status int, err error) {
	reqBody := genRequest{
		Messages:    []genMessage{{Content: query, Role: "ROLE_USER"}},
		FolderID:    r.folderID,
		FixMisspell: true,
	}
	if len(r.sites) > 0 {
		reqBody.Site = &siteFilter{Site: r.sites}
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", 0, fmt.Errorf("marshal search request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, genSearchURL, bytes.NewReader(body))
	if err != nil {
		return "", 0, fmt.Errorf("build search request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-data-logging-enabled", "false")
	req.Header.Set("Authorization", "Api-Key "+r.apiKey)

	resp, err := r.client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("search request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", resp.StatusCode, fmt.Errorf("read search response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, nil
	}
	return bestContent(raw), resp.StatusCode, nil
}

// bestContent берёт самый длинный message.content. Элемент массива иногда приходит
// строкой, а не объектом — такие пропускаем.
func bestContent(raw []byte) string {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		best := ""
		for _, el := range arr {
			var c genChunk
			if json.Unmarshal(el, &c) != nil {
				continue
			}
			if len(c.Message.Content) > len(best) {
				best = c.Message.Content
			}
		}
		return best
	}
	var one genChunk
	if json.Unmarshal(raw, &one) == nil {
		return one.Message.Content
	}
	return ""
}

// 8->7, 10 цифр -> +7; "" если не 11 цифр
func normalize(match string) string {
	if match == "" {
		return ""
	}
	digits := nonDigit.ReplaceAllString(match, "")
	switch {
	case len(digits) == 11 && digits[0] == '8':
		digits = "7" + digits[1:]
	case len(digits) == 10:
		digits = "7" + digits
	}
	if len(digits) != 11 {
		return ""
	}
	return digits
}

func isHotline(phone string) bool {
	return len(phone) == 11 && strings.HasPrefix(phone, "7800")
}

// describe: краткое описание точки из ответа без телефона, markdown и сносок [N].
func describe(answer, phoneMatch string) string {
	s := answer
	if phoneMatch != "" {
		s = strings.Replace(s, phoneMatch, "", 1)
	}
	s = strings.ReplaceAll(s, "*", "")
	s = reCite.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ") // схлопывает пробелы, включая \xa0

	s = strings.TrimLeft(s, "—–-:•·,. ")
	low := strings.ToLower(s)
	for _, p := range []string{"номер телефона", "телефон"} {
		if strings.HasPrefix(low, p) {
			s = strings.TrimSpace(s[len(p):])
			s = strings.TrimLeft(s, "—–-:•·,. ")
			break
		}
	}

	const maxLen = 200
	if r := []rune(s); len(r) > maxLen {
		s = strings.TrimSpace(string(r[:maxLen])) + "…"
	}
	return s
}

// Restrict calendar hints to a labelled line from a single-venue response.
func extractAddress(answer string) string {
	if len(rePhone.FindAllString(answer, 2)) != 1 {
		return ""
	}
	var result string
	for _, line := range strings.Split(answer, "\n") {
		line = strings.TrimSpace(strings.ReplaceAll(line, "*", ""))
		label, value, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(label), "Адрес") {
			continue
		}
		value = strings.Trim(strings.TrimSpace(reCite.ReplaceAllString(value, "")), " .")
		if result != "" || len([]rune(value)) > 180 || strings.ContainsAny(value, "<>[]:/") || !strings.ContainsAny(value, "0123456789") {
			return ""
		}
		result = value
	}
	return result
}
