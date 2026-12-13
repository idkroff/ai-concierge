package usecase

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"

	"github.com/kljensen/snowball/russian"

	"tg_bot/internal/domain/entity"
)

var Moscow = func() *time.Location {
	l, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		panic(err)
	}
	return l
}()

type MatchKind string

const (
	One     MatchKind = "one"
	Several MatchKind = "several"
	Past    MatchKind = "past"
	None    MatchKind = "none"
)

type Matcher struct{ Loc *time.Location }
type MatchResult struct {
	Kind     MatchKind
	Bookings []entity.Booking
}

func NormKey(value string) string {
	words := strings.FieldsFunc(strings.ReplaceAll(strings.ToLower(value), "ё", "е"), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i, w := range words {
		words[i] = russian.Stem(w, true)
	}
	return strings.Join(words, " ")
}

func distance(a, b []rune) int {
	row := make([]int, len(a)+1)
	for i := range row {
		row[i] = i
	}
	for j, y := range b {
		prev := row[0]
		row[0] = j + 1
		for i, x := range a {
			cost := 1
			if x == y {
				cost = 0
			}
			prev, row[i+1] = row[i+1], min(row[i]+1, row[i+1]+1, prev+cost)
		}
	}
	return row[len(a)]
}

var venueWords = map[string]string{"ресторан": "restaurant", "ресторане": "restaurant", "кафе": "cafe", "бар": "bar", "баре": "bar"}
var leadingPreposition = regexp.MustCompile(`(?i)^(?:в|во) +`)

func restaurantName(raw string) string {
	name := strings.TrimSpace(leadingPreposition.ReplaceAllString(strings.TrimSpace(raw), ""))
	return strings.Trim(name, "«»\"")
}

func nameMatches(name string, b entity.Booking) bool {
	if name == "" {
		return true
	}
	have := strings.Fields(NormKey(b.Restaurant) + " " + b.RestaurantNorm)
	tokens := strings.Fields(NormKey(name))
	for _, token := range tokens {
		matched := false
		for _, word := range have {
			a, z := []rune(token), []rune(word)
			// Short names and branch numbers must match exactly.
			if token == word || len(a) >= 5 && len(z) >= 5 && distance(a, z) <= min(2, min(len(a), len(z))/5) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return len(tokens) > 0
}

func ResolveDate(ref string, now time.Time) (time.Time, bool) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch ref {
	case "today":
		return today, true
	case "tomorrow":
		return today.AddDate(0, 0, 1), true
	case "yesterday":
		return today.AddDate(0, 0, -1), true
	case "day_after_tomorrow":
		return today.AddDate(0, 0, 2), true
	}
	if len(ref) == 4 && strings.HasPrefix(ref, "wd:") && ref[3] >= '1' && ref[3] <= '7' {
		return today.AddDate(0, 0, (int(ref[3]-'0')+7-int(today.Weekday()))%7), true
	}
	if strings.HasPrefix(ref, "d:") {
		for y := today.Year(); y <= today.Year()+4; y++ {
			d, err := time.ParseInLocation("02.01.2006", fmt.Sprintf("%s.%04d", ref[2:], y), now.Location())
			if err == nil && !d.Before(today) {
				return d, true
			}
		}
	}
	d, err := time.ParseInLocation("2006-01-02", ref, now.Location())
	return d, err == nil
}

func (m Matcher) Match(f SearchFeatures, bookings []entity.Booking, now time.Time) MatchResult {
	if m.Loc == nil {
		m.Loc = Moscow
	}
	f.RestaurantName = restaurantName(f.RestaurantName)
	if generic := venueWords[strings.ToLower(f.RestaurantName)]; generic != "" && (f.VenueType == "" || f.VenueType == generic) {
		f.RestaurantName = ""
		f.VenueType = generic
	}
	date, valid := ResolveDate(f.Date, now.In(m.Loc))
	var active []entity.Booking
	var past *entity.Booking
	for _, b := range bookings {
		// FR-06: an omitted type is unconstrained, but a missing stored
		// type cannot prove a match for an explicit user constraint.
		if b.Status != "confirmed" || f.VenueType != "" && f.VenueType != b.VenueType {
			continue
		}
		t := b.StartsAt.In(m.Loc)
		if f.Time != "" && f.Time != t.Format("15:04") {
			continue
		}
		if f.Date != "" && (!valid || date.Format(time.DateOnly) != t.Format(time.DateOnly) && !(strings.HasPrefix(f.Date, "d:") && date.Year()-1 == t.Year() && date.Format("02.01") == t.Format("02.01") && t.Before(now))) {
			continue
		}
		if !nameMatches(f.RestaurantName, b) {
			continue
		}
		if t.After(now) {
			active = append(active, b)
		} else if past == nil || t.After(past.StartsAt) {
			past = &b
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].StartsAt.Before(active[j].StartsAt) })
	switch {
	case len(active) == 1:
		return MatchResult{One, active}
	case len(active) > 1:
		return MatchResult{Several, active}
	case past != nil:
		return MatchResult{Past, []entity.Booking{*past}}
	default:
		return MatchResult{Kind: None}
	}
}
