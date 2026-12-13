package service

import (
	"regexp"
	"strings"
)

var transcriptWord = regexp.MustCompile(`[\pL\pN]+`)

// Some recognizers return an increasingly long prefix on successive
// completed events. Keep only the preceding hypothesis for comparison.
// Identity and VAD boundaries distinguish "да" said in separate turns.
type inputTranscript struct {
	previous  []string
	item      string
	newSpeech bool
}

func (a *inputTranscript) completed(item, text string) string {
	text = strings.TrimSpace(text)
	positions := transcriptWord.FindAllStringIndex(text, -1)
	if len(positions) == 0 {
		return ""
	}
	words := make([]string, len(positions))
	for i, pos := range positions {
		words[i] = strings.ToLower(text[pos[0]:pos[1]])
	}
	prev := a.previous
	sameItem := item != "" && a.item == item && !a.newSpeech
	a.previous, a.item, a.newSpeech = words, item, false
	if len(prev) == 0 || len(prev) > len(words) {
		return text
	}
	for i, w := range prev {
		if w != words[i] {
			return text
		}
	}
	if len(prev) == len(words) {
		if sameItem || len(words) > 3 {
			return ""
		}
		return text
	}
	// Across independent turns do not remove an isolated "не"/"да"/"нет".
	if len(prev) == 1 && !sameItem {
		return text
	}
	return text[positions[len(prev)][0]:]
}
