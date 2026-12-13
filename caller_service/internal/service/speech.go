package service

import (
	"regexp"
	"strings"
	"time"

	"concierge/internal/models"
)

// Output role in the TTS settings controls voice style, not the speaker's
// identity. Do not send unreviewed PCM to the phone.
type speechGate struct {
	held        []byte
	since       time.Time
	authorized  bool
	blocked     bool
	dateBlocked bool
	interrupted bool
	rejected    string
}

type dialogue struct {
	task          string
	customer      string
	interactive   bool
	announced     bool
	retried       bool
	correcting    bool
	deleting      string
	deleteTimeout <-chan time.Time
}

var identity = regexp.MustCompile(` (?:меня (?:зовут|звать|величают)|мое имя|на мое имя|я (?:сам |сама )?(?:клиент|клиентка|человек)|я (?:вовсе )?не (?:бот|робот|помощник|ассистент)|я и есть (?:клиент|клиентка)|у меня (?:есть )?(?:бронь|забронирован столик)|моя бронь|мою бронь|я (?:бронировал|бронировала|забронировал|забронировала) (?:у вас )?столик|звоню от своего имени|my name is) `)
var salutation = regexp.MustCompile(` (?:здравствуйте|здравствуй|приветствую|привет|добрый (?:день|вечер)|доброе утро|доброго времени суток) `)

func normalized(s string) string {
	return " " + strings.Join(transcriptWord.FindAllString(strings.ReplaceAll(strings.ToLower(s), "ё", "е"), -1), " ") + " "
}

func (d *dialogue) unsafe(text string) bool {
	phrase := normalized(text)
	if identity.MatchString(phrase) {
		return true
	}
	if d.customer != "" {
		name := normalized(d.customer)
		first := strings.Fields(name)
		if len(first) > 0 {
			for _, prefix := range []string{" я ", " я это ", " это ", " с вами ", " говорит ", " вас беспокоит ", " вас приветствует ", " на связи ", " я буду ", " мое имя "} {
				if strings.Contains(phrase, prefix+first[0]+" ") {
					return true
				}
			}
		}
	}
	return false
}

// A finalized text event often precedes the last audio packets. Release the
// approved buffer immediately, then stream the remaining packets as they come.
func (g *speechGate) audio(pcm []byte, play func([]byte) error) error {
	if len(pcm) == 0 || g.blocked || g.interrupted {
		return nil
	}
	if g.authorized {
		return play(pcm)
	}
	if len(g.held) == 0 {
		g.since = time.Now()
	}
	if len(g.held)+len(pcm) > 16000*20 {
		g.blocked = true
		g.held = nil
		return nil
	}
	g.held = append(g.held, pcm...)
	return nil
}

func (g *speechGate) check(text string, d *dialogue, stats *summary, play func([]byte) error) error {
	if g.interrupted || g.blocked || text == "" {
		return nil
	}
	if !g.since.IsZero() {
		stats.MaxAudioHoldMS = max(stats.MaxAudioHoldMS, time.Since(g.since).Milliseconds())
		g.since = time.Time{}
	}
	g.dateBlocked = models.AmbiguousDate(d.task, text)
	if g.dateBlocked || d.unsafe(text) {
		g.blocked = true
		g.rejected = text
		g.held = nil
		if g.authorized {
			return play([]byte{})
		}
		return nil
	}
	g.authorized = true
	if len(g.held) == 0 {
		return nil
	}
	buf := g.held
	g.held = nil
	return play(buf)
}

// Keep rejected generations visible to the bot with a clear distinction
// from statements that reached the telephone. Never include these in logs.
func (g *speechGate) record(spoken string) string {
	if g.interrupted && !g.authorized {
		// The other party kept talking while the model was generating.
		// No reviewed audio left this gate, so no reply belongs in the conversation.
		return ""
	}
	if !g.blocked {
		if g.interrupted && spoken != "" {
			return "[Реплика прервана] " + spoken
		}
		return spoken
	}
	if g.dateBlocked {
		return "[Реплика заблокирована проверкой даты] " + g.rejected
	}
	if g.rejected != "" {
		spoken = g.rejected
	}
	if spoken == "" {
		return "[Аудио без проверяемого текста заблокировано]"
	}
	return "[Реплика заблокирована проверкой роли] " + spoken
}

type responder interface {
	DeleteUnplayedItem(string) error
	UpdateInstructions(string) error
	Respond() error
}

func (d *dialogue) correct(ai responder, unplayedID string) bool {
	if d.retried {
		return false
	}
	d.retried = true
	if unplayedID != "" {
		if ai.DeleteUnplayedItem(unplayedID) != nil {
			return false
		}
		d.deleting = unplayedID
		d.deleteTimeout = time.After(1500 * time.Millisecond)
		return true
	}
	return d.regenerate(ai)
}

func (d *dialogue) clearDelete() {
	d.deleting = ""
	d.deleteTimeout = nil
}

func (d *dialogue) regenerate(ai responder) bool {
	d.clearDelete()
	d.correcting = true
	prompt := models.BuildInstructions(time.Now(), d.interactive, d.task)
	if d.announced {
		prompt = models.ContinueInstructions(time.Now(), d.interactive, d.task)
	}
	prompt += "\nПредыдущий вариант не был передан собеседнику. Сформулируй реплику заново от лица голосового помощника. Пиши месяц только словами. Не называй себя по имени. Сообщи просьбу в третьем лице или ответь на последний вопрос собеседника. Если собеседник объяснил отказ, поблагодари и попрощайся."
	return ai.UpdateInstructions(prompt) == nil && ai.Respond() == nil
}
