package service

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"concierge/internal/models"
)

// Keep one question outstanding, keyed separately on each side of the
// Telegram ↔ Realtime bridge. Do not feed a reply to the conversation model
// as a request to improvise another turn.
type clarification struct {
	id, toolID      string
	ready           <-chan replyAudio
	waitForCallee   bool
	discardResponse bool
}

type speechFunc func(context.Context, string) ([]byte, error)

type replyAudio struct {
	spoken   string
	pcm      []byte
	timedOut bool
	err      error
}

// Only the addressee can start a new conversational turn after a tool call.
// Ignore a late generation in its entirety, even if speech begins halfway
// through it. Input transcripts and transport errors still reach the caller.
func (q *clarification) discard(kind string) bool {
	if kind == "input_audio_buffer.speech_started" && q.id == "" && q.ready == nil {
		q.waitForCallee = false
	}
	if !strings.HasPrefix(kind, "response.") || (!q.waitForCallee && !q.discardResponse) {
		return false
	}
	q.discardResponse = kind != "response.done"
	return true
}

func spokenReply(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	first, n := utf8.DecodeRuneInString(text)
	text = string(unicode.ToUpper(first)) + text[n:]
	last, _ := utf8.DecodeLastRuneInString(text)
	if !strings.ContainsRune(".!?…", last) {
		text += "."
	}
	return text
}

func (q *clarification) start(ctx context.Context, synthesize speechFunc, text string, timedOut bool) {
	done := make(chan replyAudio, 1)
	q.ready = done
	go func() {
		pcm, err := synthesize(ctx, text)
		done <- replyAudio{spoken: text, pcm: pcm, timedOut: timedOut, err: err}
	}()
}

func (d *dialogue) permittedAnswer(s string) bool {
	return models.PermittedText(s) && !d.unsafe(s) && !models.AmbiguousDate(d.task, s) && !strings.ContainsAny(s, "{}<>")
}
