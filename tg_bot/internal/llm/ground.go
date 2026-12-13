package llm

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/usecase"
)

// Extract literal constraints independently of inference. The model may
// otherwise fill a missing source date with the reference date or invent
// a venue type from the name of a chain.
var (
	venueWord         = regexp.MustCompile(`(?:^|[^\pL])(ресторан[а-я]*|кафе|бар(?:е|а|у|ом)?)(?:$|[^\pL])`)
	dateWord          = regexp.MustCompile(`(?:^|[^\pL\d])(послезавтра|сегодня[а-я]*|завтра[а-я]*|вчера[а-я]*|понедельни[а-я]*|вторни[а-я]*|сред(?:а|у|ы|е)|четвер[а-я]*|пятни[а-я]*|суббот[а-я]*|воскрес[а-я]*|[0-9]{1,2}\.[0-9]{1,2}(?:\.[0-9]{4})?|[0-9]{1,2} +(?:января|февраля|марта|апреля|мая|июня|июля|августа|сентября|октября|ноября|декабря))`)
	clockWord         = regexp.MustCompile(`(?:^|[^0-9])([01]?[0-9]|2[0-3]):([0-5][0-9])(?:$|[^0-9])`)
	timeHint          = regexp.MustCompile(`(?:утр|вечер|полд[еян]|полноч|дня|час(?:а|ов)?\s*(?:$|[,.])|(?:на|к|с|в) +[0-9]{1,2}(?:$|[^\d]))`)
	targetPreposition = regexp.MustCompile(`(?:^| )(на|к)$`)
)
var dateRoots = []struct{ prefix, code string }{
	{"сегодня", "today"}, {"завтра", "tomorrow"}, {"послезавтра", "day_after_tomorrow"}, {"вчера", "yesterday"},
	{"понедельни", "wd:1"}, {"вторни", "wd:2"}, {"сред", "wd:3"}, {"четвер", "wd:4"}, {"пятни", "wd:5"}, {"суббот", "wd:6"}, {"воскрес", "wd:7"},
}

func dateCode(value string) string {
	for _, v := range dateRoots {
		if strings.HasPrefix(value, v.prefix) {
			return v.code
		}
	}
	if parts := strings.Split(value, "."); len(parts) >= 2 {
		day, _ := strconv.Atoi(parts[0])
		month, _ := strconv.Atoi(parts[1])
		if len(parts) == 3 {
			return fmt.Sprintf("%s-%02d-%02d", parts[2], month, day)
		}
		return fmt.Sprintf("d:%02d.%02d", day, month)
	}
	fields := strings.Fields(value)
	if len(fields) == 2 {
		day, _ := strconv.Atoi(fields[0])
		for j, m := range strings.Fields("января февраля марта апреля мая июня июля августа сентября октября ноября декабря") {
			if fields[1] == m {
				return fmt.Sprintf("d:%02d.%02d", day, j+1)
			}
		}
	}
	return ""
}

func groundFeatures(i *usecase.Intent, text string) {
	if i.Type != entity.Cancel && i.Type != entity.Reschedule {
		return
	}
	lower := strings.ToLower(strings.Join(strings.Fields(text), " "))
	i.VenueType = ""
	if v := venueWord.FindStringSubmatch(lower); v != nil {
		switch {
		case strings.HasPrefix(v[1], "бар"):
			i.VenueType = "bar"
		case v[1] == "кафе":
			i.VenueType = "cafe"
		default:
			i.VenueType = "restaurant"
		}
	}
	dates := dateWord.FindAllStringSubmatchIndex(lower, -1)
	if len(dates) == 0 && !strings.Contains(lower, "недел") && !strings.Contains(lower, "через") && !strings.Contains(lower, "числ") && !strings.Contains(lower, "месяц") {
		i.SearchDate = ""
	} else if len(dates) == 1 {
		pos := dates[0]
		code := dateCode(lower[pos[2]:pos[3]])
		before := strings.TrimSpace(lower[:pos[2]])
		if i.Type == entity.Cancel || !targetPreposition.MatchString(before) || i.ShiftMinutes != 0 {
			i.SearchDate = code
			if i.NewDate == code {
				i.NewDate = ""
			}
		} else if i.Type == entity.Reschedule {
			i.SearchDate = ""
			i.NewDate = code
		}
	} else if len(dates) == 2 && i.Type == entity.Reschedule {
		// Resolve the explicit "с ... на ..." construction. Leave other
		// orderings, including a target mentioned first, to the language model.
		a, b := dates[0], dates[1]
		if strings.HasSuffix(strings.TrimSpace(lower[:a[2]]), "с") && targetPreposition.MatchString(strings.TrimSpace(lower[:b[2]])) {
			i.SearchDate = dateCode(lower[a[2]:a[3]])
			i.NewDate = dateCode(lower[b[2]:b[3]])
		}
	}
	clocks := clockWord.FindAllStringSubmatchIndex(lower, -1)
	if len(clocks) == 0 && !timeHint.MatchString(dateWord.ReplaceAllString(lower, " ")) {
		i.SearchTime = ""
	}
	for _, loc := range clocks {
		hh, _ := strconv.Atoi(lower[loc[2]:loc[3]])
		clock := fmt.Sprintf("%02d:%s", hh, lower[loc[4]:loc[5]])
		if i.Type == entity.Cancel {
			i.SearchTime = clock
		} else if targetPreposition.MatchString(strings.TrimSpace(lower[:loc[2]])) {
			i.NewTime = clock
			if len(clocks) == 1 {
				i.SearchTime = ""
			}
		} else if len(clocks) > 1 || i.ShiftMinutes != 0 {
			i.SearchTime = clock
		}
	}
	if i.Type == entity.Cancel {
		i.NewDate = ""
		i.NewTime = ""
		i.ShiftMinutes = 0
	}
}
