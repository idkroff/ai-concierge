package usecase

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

var (
	ErrInvalidValue = errors.New("invalid preference value")
	firstPerson     = regexp.MustCompile(`(?i)(?:^|[^а-яё])(?:я|мне|люблю|предпочитаю|прошу|хочу|выбираю|заказываю)(?:$|[^а-яё])`)
	thirdPerson     = regexp.MustCompile(`(?i)(?:^|[^а-яё])(?:мам[аыеу]|пап[аыеу]|друзья|друзьям|друг|подруг[аеи]|сын|дочь|дочери|жен[аеы]|муж|сестр[аеы]|брат|коллег[аи]|гост[ьяю]|он|она|они|его|её|их) +(обычно |всегда |теперь |больше всего |очень )?(?:любит|любят|нрав|предпочита|прос|хоч|выбира|заказ|удобно)|(?:^|[^а-яё])(?:моя|мой|моей|мои|моим) (?:мам|пап|друг|подруг|жен|муж|сын|дочь|сестр|брат|коллег|гост)`)
	sensitive       = regexp.MustCompile(`(?i)(язв|гипоглик|лечебн|медик|диетолог|индивидуальн.{0,8}диет|терапи|воспалени|давлени|инфаркт|экзем|лекарств|аллерг|непереносим|врач|диабет|заболев|медицин|диагноз|астм|здоровь|болезн|целиаки|анафилак|гастрит|гипертон|инсулин|беремен|эпилеп|антибиотик|противопоказ|онколог|симптом|анемия|вегетососуд|инвалид|зрени[ея]|глухо|операци[яи]|панкреат|сердечн|безглютенов.{0,20}назнач|назначен.{0,20}диет|не переношу|[0-9][0-9 ()-]{8,}[0-9]|@)`)
	notPersistent   = regexp.MustCompile(`(?i)((?:в|на) (?:этот|эту|это|ближайшую|ближайший|ближайшее) (?:понедельник|вторник|среду|четверг|пятницу|субботу|воскресенье|неделю|вечер|утро)|в другие дни .{0,15}разн|разово|в этот раз|на этот раз|только сегодня|один раз|только завтра|для (мам|пап|друг|подруг|жен|муж|гост)|(?:^|[^а-яё])(мама|папа|друг|подруга|сын|дочь|жена|муж|клиент|коллега) (любит|просит|хочет|предпочитает))`)
)

func Sensitive(s string) bool { return sensitive.MatchString(s) }
func ValidValue(cat entity.PrefCategory, s string) bool {
	if strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 100 || Sensitive(s) || thirdPerson.MatchString(s) || notPersistent.MatchString(s) || strings.ContainsAny(s, "\n\r\x00") {
		return false
	}
	switch cat {
	case entity.Hall, entity.Table, entity.Menu:
		return true
	case entity.Time:
		_, err := time.Parse("15:04", s)
		return err == nil && len(s) == 5
	}
	return false
}

func ValidFact(f ExtractedFact, msg UserMessage) bool {
	if f.SourceMessageID != msg.MessageID || f.Permanence != "permanent" || f.Subject != "self" || f.Health || !ValidValue(f.Category, f.Value) || Sensitive(msg.Text) || Sensitive(f.ValueNormalized) || thirdPerson.MatchString(f.ValueNormalized) {
		return false
	}
	if notPersistent.MatchString(msg.Text) || thirdPerson.MatchString(f.Evidence) || thirdPerson.MatchString(msg.Text) && !firstPerson.MatchString(f.Evidence) {
		return false
	}
	return strings.TrimSpace(f.Evidence) != "" && strings.Contains(strings.ToLower(msg.Text), strings.ToLower(f.Evidence))
}

func Cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, x, y float64
	for i, v := range a {
		u, w := float64(v), float64(b[i])
		dot += u * w
		x += u * u
		y += w * w
	}
	if x == 0 || y == 0 {
		return 0
	}
	return dot / math.Sqrt(x*y)
}

type MemoryInput struct {
	Key string
	UserMessage
	UserID int64
	At     time.Time
}

// Source timestamps are compared under the same lock as the write. A message
// already waiting in an extractor shard must not undo a later manual action.
// The queue is process-local, so its per-category barriers can be as well.
type preferenceBarrier struct {
	sync.Mutex
	cutoffs map[entity.PrefCategory]time.Time
}

type MemoryUsecase struct {
	barriers    sync.Map
	Preferences repo.PreferenceRepository
	Model       Model
	Events      EventLogger
	Threshold   float64
	Notify      func(int64, []entity.Preference)
	queues      []chan MemoryInput
}

func (m *MemoryUsecase) barrier(uid int64) *preferenceBarrier {
	b, _ := m.barriers.LoadOrStore(uid, &preferenceBarrier{cutoffs: make(map[entity.PrefCategory]time.Time)})
	return b.(*preferenceBarrier)
}

func (m *MemoryUsecase) Remove(ctx context.Context, p *entity.Preference, versionOnly bool) error {
	g := m.barrier(p.UserID)
	g.Lock()
	defer g.Unlock()
	var err error
	if versionOnly {
		_, err = m.Preferences.ForgetVersion(ctx, p.UserID, p.ID)
	} else {
		err = m.Preferences.DeleteFact(ctx, p.UserID, p.FactKey)
	}
	if err == nil {
		g.cutoffs[p.Category] = time.Now()
	}
	return err
}

func (m *MemoryUsecase) Start(ctx context.Context, n, capacity int, debounce time.Duration) {
	if n < 1 {
		n = 4
	}
	if capacity < 1 {
		capacity = 256
	}
	if m.Threshold <= 0 {
		m.Threshold = .9
	}
	for range n {
		q := make(chan MemoryInput, capacity)
		m.queues = append(m.queues, q)
		go m.run(ctx, q, debounce)
	}
}

func (m *MemoryUsecase) Submit(in MemoryInput) {
	if len(m.queues) == 0 || in.UserID <= 0 {
		return
	}
	if in.Key == "" {
		in.Key = id()
	}
	select {
	case m.queues[in.UserID%int64(len(m.queues))] <- in:
	default:
		m.log(in, "extractor_dropped", map[string]any{"messages": 1})
	}
}

func (m *MemoryUsecase) log(in MemoryInput, name string, attrs map[string]any) {
	if m.Events != nil {
		m.Events.Log(entity.Event{UserID: in.UserID, StartedAt: in.At, Type: name, Attrs: attrs})
	}
}

func (m *MemoryUsecase) run(ctx context.Context, q <-chan MemoryInput, debounce time.Duration) {
	for {
		var first MemoryInput
		select {
		case <-ctx.Done():
			return
		case first = <-q:
		}
		byUser := map[int64][]MemoryInput{first.UserID: {first}}
		order := []int64{first.UserID}
		timer := time.NewTimer(debounce)
	collect:
		for count := 1; count < cap(q); count++ {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				break collect
			case in := <-q:
				if _, seen := byUser[in.UserID]; !seen {
					order = append(order, in.UserID)
				}
				byUser[in.UserID] = append(byUser[in.UserID], in)
			}
		}
		timer.Stop()
		for _, id := range order {
			for batch := byUser[id]; len(batch) > 0; {
				n := min(8, len(batch))
				c, cancel := context.WithTimeout(ctx, 25*time.Second)
				saved, err := m.process(c, batch[:n])
				cancel()
				if err != nil {
					m.log(batch[0], "extractor_failed", map[string]any{"messages": n})
				}
				if len(saved) > 0 && m.Notify != nil && ctx.Err() == nil {
					m.Notify(id, saved)
				}
				batch = batch[n:]
			}
		}
	}
}

func (m *MemoryUsecase) process(ctx context.Context, batch []MemoryInput) ([]entity.Preference, error) {
	first := batch[0]
	active, err := m.Preferences.ListActive(ctx, first.UserID)
	if err != nil {
		return nil, err
	}
	msgs := make([]UserMessage, 0, len(batch))
	keys := make([]string, 0, len(batch))
	sources := make(map[int]MemoryInput)
	for _, in := range batch {
		if Sensitive(in.Text) {
			continue
		}
		msgs = append(msgs, in.UserMessage)
		keys = append(keys, in.Key)
		sources[in.MessageID] = in
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	start := time.Now()
	facts, err := m.Model.Extract(ctx, msgs, active)
	m.log(first, "llm_call", map[string]any{"purpose": "memory", "kind": "completion", "attempts": 1, "messages": len(msgs), "message_keys": keys, "ms": time.Since(start).Milliseconds()})
	if err != nil {
		return nil, err
	}
	var saved []entity.Preference
	sort.SliceStable(facts, func(i, j int) bool {
		return sources[facts[i].SourceMessageID].At.Before(sources[facts[j].SourceMessageID].At)
	})
	for _, f := range facts {
		in, ok := sources[f.SourceMessageID]
		if !ok || !ValidFact(f, in.UserMessage) {
			continue
		}
		quote := []rune(in.Text)
		if thirdPerson.MatchString(in.Text) || strings.ContainsAny(in.Text, ".!?;\n") && len(strings.FieldsFunc(in.Text, func(r rune) bool { return strings.ContainsRune(".!?;\n", r) })) > 1 {
			if thirdPerson.MatchString(f.Evidence) {
				continue
			}
			quote = []rune(f.Evidence)
		}
		if len(quote) > 100 {
			quote = append(quote[:100], '…')
		}
		p := entity.Preference{UserID: in.UserID, StartedAt: in.At, Category: f.Category, Value: strings.TrimSpace(f.Value), ValueNormalized: f.ValueNormalized, SourceType: "message", SourceRef: fmt.Sprintf("%d:%d", in.UserID, f.SourceMessageID), SourceQuote: string(quote)}
		if err := m.prepare(ctx, &p); err != nil {
			return saved, err
		}
		for attempt := 0; attempt < 2; attempt++ {
			duplicate := false
			var replaces *entity.Preference
			for i := range active {
				old := &active[i]
				if old.Category != p.Category || !old.IsActive {
					continue
				}
				if old.NormKey == p.NormKey || NormKey(old.Value) == NormKey(p.Value) || Cosine(old.Embedding, p.Embedding) >= m.Threshold {
					duplicate = true
					break
				}
				if p.Category != entity.Menu {
					replaces = old
				}
			}
			if duplicate {
				break
			}
			g := m.barrier(p.UserID)
			g.Lock()
			if cutoff := g.cutoffs[p.Category]; !cutoff.IsZero() && !in.At.After(cutoff) {
				g.Unlock()
				break
			}
			err = m.save(ctx, &p, replaces)
			g.Unlock()
			if errors.Is(err, repo.ErrVersionConflict) && attempt == 0 {
				active, err = m.Preferences.ListActive(ctx, first.UserID)
				if err != nil {
					return saved, err
				}
				continue
			}
			if err != nil {
				return saved, err
			}
			if replaces != nil {
				replaces.IsActive = false
			}
			active = append(active, p)
			saved = append(saved, p)
			break
		}
	}
	return saved, nil
}

func (m *MemoryUsecase) prepare(ctx context.Context, p *entity.Preference) error {
	p.ID = ulid.Make().String()
	p.IsActive = true
	p.CreatedAt = time.Now().UTC()
	if p.ValueNormalized == "" {
		p.ValueNormalized = strings.ToLower(p.Value)
	}
	p.NormKey = NormKey(p.ValueNormalized)
	start := time.Now()
	vec, err := m.Model.Embed(ctx, p.Value)
	m.log(MemoryInput{UserID: p.UserID, At: p.StartedAt}, "llm_call", map[string]any{"kind": "embedding", "purpose": "memory", "attempts": 1, "ms": time.Since(start).Milliseconds()})
	if err != nil {
		return err
	}
	p.Embedding = vec
	return nil
}

func (m *MemoryUsecase) save(ctx context.Context, p, previous *entity.Preference) error {
	var replaces string
	p.FactKey = p.ID
	p.Version = 1
	if previous != nil {
		replaces = previous.ID
		p.FactKey = previous.FactKey
		p.Version = previous.Version + 1
	}
	if err := m.Preferences.AddVersion(ctx, p, replaces); err != nil {
		return err
	}
	m.log(MemoryInput{UserID: p.UserID, At: p.StartedAt}, "preference_saved", map[string]any{"pref_id": p.ID, "category": p.Category, "version": p.Version})
	return nil
}

func (m *MemoryUsecase) Fix(ctx context.Context, in MemoryInput, old *entity.Preference) error {
	if old.UserID != in.UserID || !old.IsActive {
		return repo.ErrPreferenceNotFound
	}
	if !ValidValue(old.Category, in.Text) {
		return ErrInvalidValue
	}
	if NormKey(in.Text) == NormKey(old.Value) {
		return nil
	}
	if validator, ok := m.Model.(ManualValidator); ok {
		start := time.Now()
		valid, err := validator.ValidateManual(ctx, old.Category, in.Text)
		m.log(in, "llm_call", map[string]any{"purpose": "manual_validation", "kind": "completion", "attempts": 1, "ms": time.Since(start).Milliseconds()})
		if err != nil {
			return err
		}
		if !valid {
			return ErrInvalidValue
		}
	}
	p := entity.Preference{UserID: in.UserID, StartedAt: in.At, Category: old.Category, Value: in.Text, SourceType: "manual", SourceRef: "manual"}
	if err := m.prepare(ctx, &p); err != nil {
		return err
	}
	g := m.barrier(in.UserID)
	g.Lock()
	defer g.Unlock()
	if err := m.save(ctx, &p, old); err != nil {
		return err
	}
	g.cutoffs[old.Category] = time.Now()
	m.log(in, "preference_forgotten", map[string]any{"pref_id": old.ID, "how": "fix"})
	return nil
}
