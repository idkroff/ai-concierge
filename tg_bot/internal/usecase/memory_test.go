package usecase

import (
	"strings"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/memorytest"
)

func addPref(t *testing.T, s *repo.Store, value string, cat entity.PrefCategory) entity.Preference {
	t.Helper()
	p := entity.Preference{UserID: 1, ID: id(), FactKey: id(), Category: cat, Version: 1, Value: value, NormKey: NormKey(value), SourceRef: "manual", IsActive: true, CreatedAt: time.Now(), StartedAt: time.Now()}
	if err := s.Preferences.AddVersion(t.Context(), &p, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

func fact(val string) ExtractedFact {
	return ExtractedFact{SourceMessageID: 23, Category: entity.Hall, Value: val, ValueNormalized: val, Evidence: val, Subject: "self", Permanence: "permanent"}
}

func TestTC20TC21TC22TC23VersionedFacts(t *testing.T) {
	b, m, _, _ := fixture()
	ctx := t.Context()
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: m, Threshold: .9}
	save := func(val string, n int) []entity.Preference {
		m.facts = []ExtractedFact{fact(val)}
		out, err := mem.process(ctx, []MemoryInput{input("я всегда выбираю " + val)})
		if err != nil || len(out) != n {
			t.Fatalf("%s: %v %+v", val, err, out)
		}
		return out
	}
	p := save("тихий зал", 1)[0]
	save("тихий зал", 0)
	save("аллергия на орехи", 0)
	q := save("веранда", 1)[0]
	if q.Version != 2 || p.FactKey != q.FactKey {
		t.Fatal(p, q)
	}
	restored, err := mem.Preferences.ForgetVersion(ctx, 1, q.ID)
	if err != nil || restored == nil || restored.ID != p.ID {
		t.Fatal(restored, err)
	}
	if _, err = mem.Preferences.ForgetVersion(ctx, 1, p.ID); err != nil {
		t.Fatal(err)
	}
	if a, _ := mem.Preferences.ListActive(ctx, 1); len(a) > 0 {
		t.Fatal(a)
	}
}

func TestTC24AppliedAndExcluded(t *testing.T) {
	b, _, c, user := fixture()
	var d Dialog
	p := addPref(t, b.Store, "тихий зал", entity.Hall)
	for _, drop := range []bool{false, true} {
		r := send(t, b, &d, user, "Забронируй столик")
		if !strings.Contains(r.Text, "Учту: тихий зал") {
			t.Fatal(r)
		}
		if drop {
			r = b.ExcludePreference(t.Context(), &d, d.Task, p.ID)
			if strings.Contains(r.Text, p.Value) {
				t.Fatal(r)
			}
		}
		result := complete(t, b, &d, user, "farewell")
		// The mock restaurant agreed but neither side spoke the wish.
		if strings.Contains(result.Text, "Не все пожелания") == drop {
			t.Fatal("missing or unexpected warning after agreement")
		}
		if strings.Contains(c.payload, p.Value) == drop {
			t.Fatal(c.payload)
		}
		if !drop && (strings.Count(c.payload, p.Value) != 1 || strings.Index(c.payload, p.Value) > strings.Index(c.payload, "Получи явное подтверждение")) {
			t.Fatal("the wish belongs in the initial request, exactly once")
		}
	}
	if _, err := b.Store.Preferences.Get(t.Context(), 1, p.ID); err != nil {
		t.Fatal(err)
	}
}

func TestMentionedWishesIgnoreUnheardText(t *testing.T) {
	lines := []TranscriptEntry{
		{Role: RoleAgent, Text: "Можно в тихом зале?"},
		{Role: RoleCallee, Text: "Столик у окна есть."},
		{Role: RoleSystem, Text: "детский стул"},
		{Role: RoleAgent, Text: "[Реплика прервана] Нужен детский стул."},
	}
	if !wishesMentioned([]string{"тихий зал", "у окна"}, lines) || wishesMentioned([]string{"тихий зал", "детский стул"}, lines) {
		t.Fatal("missed inflection or counted an interrupted turn")
	}
}

func TestTC25TC26TC28Sources(t *testing.T) {
	b, m, _, _ := fixture()
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: m, Threshold: .9}
	m.facts = []ExtractedFact{fact("тихий зал")}
	out, err := mem.process(t.Context(), []MemoryInput{input("тихий зал" + strings.Repeat("а", 141))})
	if err != nil || len(out) != 1 || len([]rune(out[0].SourceQuote)) != 101 || !strings.HasSuffix(out[0].SourceQuote, "…") {
		t.Fatal(out, err)
	}
	if err = mem.Fix(t.Context(), input("аллергия на орехи"), &out[0]); err == nil {
		t.Fatal("medical correction saved")
	}
	if err = mem.Fix(t.Context(), input("второй этаж"), &out[0]); err != nil {
		t.Fatal(err)
	}
	active, _ := mem.Preferences.ListActive(t.Context(), 1)
	if len(active) != 1 || active[0].SourceType != "manual" || active[0].SourceRef == "" || active[0].CreatedAt.IsZero() {
		t.Fatal(active)
	}
	if err = mem.Preferences.DeleteFact(t.Context(), 1, active[0].FactKey); err != nil {
		t.Fatal(err)
	}
	if items, _ := mem.Preferences.ListActive(t.Context(), 1); len(items) > 0 {
		t.Fatal(items)
	}
}

func TestTC27NoResurrection(t *testing.T) {
	b, m, _, user := fixture()
	var d Dialog
	send(t, b, &d, user, "Забронируй")
	key := d.Task.Booking.ID
	old := input("тихий зал")
	if err := b.Store.Eraser.EraseUser(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	complete(t, b, &d, user, "farewell")
	if row, _ := b.Store.Bookings.Get(t.Context(), 1, key); row != nil {
		t.Fatal("late booking survived /forget")
	}
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: m, Threshold: .9}
	m.facts = []ExtractedFact{fact("тихий зал")}
	if _, err := mem.process(t.Context(), []MemoryInput{old}); err == nil {
		t.Fatal("late fact survived /forget")
	}
}

func TestTC36ExtractorBudget(t *testing.T) {
	b, m, _, _ := fixture()
	events := StartEvents(t.Context(), b.Store.Events)
	mem := &MemoryUsecase{Preferences: b.Store.Preferences, Model: m, Threshold: .9, Events: events}
	for range 200 {
		if _, err := mem.process(t.Context(), []MemoryInput{input("текст")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := events.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range memorytest.Events(b.Store) {
		keys := ev.Attrs["message_keys"].([]string)
		if len(keys) != 1 || seen[keys[0]] {
			t.Fatal(keys)
		}
		seen[keys[0]] = true
	}
	if len(seen) != 200 {
		t.Fatal(len(seen))
	}
}
