package asterisk

import (
	"regexp"
	"time"

	"concierge/internal/budget"
)

// Only the prefix produced by tg_bot's Task.callContext may select a
// non-default recording. Additional preferences or answers are not scanned.
const stamp = `([0-9]{2}\.[0-9]{2}\.[0-9]{4} [0-9]{2}:[0-9]{2})`

var changePrefix = regexp.MustCompile(
	`^У клиента есть бронь в [^\r\n]{1,512}? на ` + stamp +
		` по Москве, [1-9][0-9]{0,2} (?:гость|гостя|гостей) на имя [\pL '-]{1,60}\. ` +
		`(Отмени эту бронь\.|Перенеси именно эту бронь на ` + stamp + ` по Москве\.) Получи явное подтверждение от ресторана\. При отказе узнай причину\. Не меняй параметры без согласования\.(?:[ \n]|$)`)

// The only return values are literals. No task, name, filename or other
// user-controlled string can reach AMI through this field.
func scenarioHeader(phone, task string) string {
	if !budget.IsTestNumber(phone) {
		return ""
	}
	const root = "Variable: TEST_PROMPT=root\r\n"
	m := changePrefix.FindStringSubmatch(task)
	if m == nil {
		return root
	}
	if _, err := time.Parse("02.01.2006 15:04", m[1]); err != nil {
		return root
	}
	if m[2] == "Отмени эту бронь." {
		return "Variable: TEST_PROMPT=cancel\r\n"
	}
	if _, err := time.Parse("02.01.2006 15:04", m[3]); err != nil {
		return root
	}
	return "Variable: TEST_PROMPT=reschedule\r\n"
}
