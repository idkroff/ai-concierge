package usecase

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"tg_bot/internal/domain/entity"
)

// The fast path is deliberately closed. It must consume the entire request,
// including every slot, before omitting model inference.
var (
	relativeDays        = map[string]string{"сегодня": "today", "завтра": "tomorrow", "послезавтра": "day_after_tomorrow", "понедельник": "wd:1", "вторник": "wd:2", "среда": "wd:3", "среду": "wd:3", "четверг": "wd:4", "пятница": "wd:5", "пятницу": "wd:5", "суббота": "wd:6", "субботу": "wd:6", "воскресенье": "wd:7"}
	simpleGreeting      = regexp.MustCompile(`(?i)^(?:здравствуй(?:те)?|привет|доброе утро|добрый (?:день|вечер)|спасибо(?: большое)?|большое спасибо|понятно|понял[аи]?|хорошо|ладно|ок(?:ей)?|благодарю|до свидания)[.!… ]*$`)
	preferenceStatement = regexp.MustCompile(`(?i)^(?:(?:я|мне|сегодня|теперь|обычно|всегда|в этот раз|на этот раз|чаще всего|как правило|как обычно) +){0,4}(?:люблю|предпочитаю|нравится|нравятся|прошу|хочется|нравилось|хочу|выбираю|сажусь|сижу|заказываю) +[^?!.\n]{1,140}[.!]?$`)
	preferenceWords     = regexp.MustCompile(`(?i)(зал|стол|веранд|кухн|окн|диван|меню|блюд|террас|этаж|угл|угол|музык|врем|место|час|\d{1,2}:\d{2})`)
	actionWords         = regexp.MustCompile(`(?i)(брон|заказать|закажи|попроси|позвон|проверь|зарезерв|сходить|запис|назнач|договор|достав|организ|оформ|подбер|перезвон|свяжи|столик на|сдела[йть])`)
	newPrefix           = regexp.MustCompile(`(?i)^(?:пожалуйста,? +)?(?:забронируй(?:те)?|забронировать|закажи(?:те)?|зарезервируй(?:те)?) +стол(?:ик)? +в +(?:(ресторане|кафе|баре) +)?(.+)$`)
	guestSuffix         = regexp.MustCompile(`(?i) +на +(\d{1,2}|одного|двоих|троих|четверых|пятерых|шестерых|семерых|восьмерых)(?: +(?:человек[а]?|гостей|гостя|персон[ы]?))?$`)
	clockSuffix         = regexp.MustCompile(`(?i) +(?:в|на) +([0-9]{1,2}:[0-9]{2})$`)
	daySuffix           = regexp.MustCompile(`(?i) +(?:на +)?(сегодня|завтра|послезавтра|понедельник|вторник|среду|четверг|пятницу|субботу|воскресенье|\d\d\.\d\d)$`)
	simpleName          = regexp.MustCompile(`^(?:[\p{Lu}][\pL0-9-]{1,40}|«[\pL0-9 -]{1,60}»|"[\pL0-9 -]{1,60}")$`)
	// Pasted phone numbers can contain non-breaking spaces and typographic
	// dashes. Count those numbers before deciding whether a lookup is needed.
	explicitNumber = regexp.MustCompile(`\+?[78](?:[\p{Zs}()\t.\p{Pd}\x{2212}]*[0-9]){10}`)
	numberLabel    = regexp.MustCompile(`(?i)(?:^|[\p{Zs},])(?:по номеру|номер телефона|номер|телефон|тел\.?)[\p{Zs}:]*$`)
	digitsOnly     = regexp.MustCompile(`[^0-9]`)
)

func explicitDestination(text string) (string, string, bool) {
	matches := explicitNumber.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return "", text, false
	}
	if len(matches) > 1 {
		return "", text, true
	}
	i, j := matches[0][0], matches[0][1]
	before, _ := utf8.DecodeLastRuneInString(text[:i])
	after, _ := utf8.DecodeRuneInString(text[j:])
	if unicode.IsLetter(before) || unicode.IsDigit(before) || unicode.IsLetter(after) || unicode.IsDigit(after) {
		return "", text, true
	}
	number := "7" + digitsOnly.ReplaceAllString(text[i:j], "")[1:]
	if number != "70000000000" && number != "70000000001" && !strings.ContainsRune("3489", rune(number[1])) {
		return "", text, true
	}
	remaining := strings.Trim(strings.TrimSpace(numberLabel.ReplaceAllString(text[:i], ""))+" "+strings.TrimSpace(text[j:]), " ,.")
	return number, strings.Join(strings.Fields(remaining), " "), false
}

func ParseSimple(text string, now time.Time) (*Intent, bool) {
	text = strings.TrimSpace(text)
	if simpleGreeting.MatchString(text) || preferenceStatement.MatchString(text) && preferenceWords.MatchString(text) && !actionWords.MatchString(text) && !changes.MatchString(text) && !directCall.MatchString(text) {
		return &Intent{Type: entity.Other}, true
	}
	_, request, bad := explicitDestination(text)
	if bad {
		return nil, false
	}
	parts := newPrefix.FindStringSubmatch(strings.TrimRight(request, ".!"))
	if parts == nil {
		return nil, false
	}
	result := &Intent{Type: entity.NewBooking, VenueType: map[string]string{"ресторане": "restaurant", "кафе": "cafe", "баре": "bar"}[strings.ToLower(parts[1])]}
	rest := parts[2]
	for range 3 {
		switch {
		case guestSuffix.MatchString(rest) && result.Guests == 0:
			matches := guestSuffix.FindStringSubmatch(rest)
			number := strings.ToLower(matches[1])
			count, _ := strconv.Atoi(number)
			if count == 0 {
				count = map[string]int{"одного": 1, "двоих": 2, "троих": 3, "четверых": 4, "пятерых": 5, "шестерых": 6, "семерых": 7, "восьмерых": 8}[number]
			}
			if count == 0 {
				return nil, false
			}
			result.Guests = uint32(count)
			rest = strings.TrimSuffix(rest, matches[0])
		case clockSuffix.MatchString(rest) && result.NewTime == "":
			matches := clockSuffix.FindStringSubmatch(rest)
			at, err := time.Parse("15:04", matches[1])
			if err != nil {
				return nil, false
			}
			result.NewTime = at.Format("15:04")
			rest = strings.TrimSuffix(rest, matches[0])
		case daySuffix.MatchString(rest) && result.NewDate == "":
			matches := daySuffix.FindStringSubmatch(rest)
			raw := strings.ToLower(matches[1])
			result.NewDate = relativeDays[raw]
			if result.NewDate == "" {
				result.NewDate = "d:" + raw
			}
			if _, ok := ResolveDate(result.NewDate, now.In(Moscow)); !ok {
				return nil, false
			}
			rest = strings.TrimSuffix(rest, matches[0])
		default:
			return nil, false
		}
	}
	if !simpleName.MatchString(rest) || changes.MatchString(rest) {
		return nil, false
	}
	result.RestaurantName = strings.Trim(rest, "«»\"")
	return result, true
}
