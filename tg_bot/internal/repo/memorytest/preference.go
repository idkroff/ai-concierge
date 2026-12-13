package memorytest

import (
	"cmp"
	"context"
	"slices"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"
)

func cloneFact(p entity.Preference) entity.Preference {
	p.Embedding = slices.Clone(p.Embedding)
	return p
}

func (p *profile) active(cats ...entity.PrefCategory) []entity.Preference {
	var out []entity.Preference
	for _, v := range p.facts {
		if v.IsActive && (len(cats) == 0 || slices.Contains(cats, v.Category)) {
			out = append(out, cloneFact(v))
		}
	}
	slices.SortFunc(out, func(a, b entity.Preference) int {
		return cmp.Or(cmp.Compare(a.Category, b.Category), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func (r preferences) ListActive(ctx context.Context, id int64) ([]entity.Preference, error) {
	return r.ListActiveByCategory(ctx, id)
}

func (r preferences) ListActiveByCategory(ctx context.Context, id int64, cats ...entity.PrefCategory) ([]entity.Preference, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profile(id).active(cats...), nil
}

func (r preferences) Get(ctx context.Context, id int64, key string) (*entity.Preference, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.profile(id).facts[key]
	if !v.IsActive {
		return nil, repo.ErrPreferenceNotFound
	}
	v = cloneFact(v)
	return &v, nil
}

func (r preferences) AddVersion(ctx context.Context, v *entity.Preference, replaces string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(v.UserID)
	if p.stale(v.StartedAt, v.CreatedAt) {
		return repo.ErrMemoryCleared
	}
	if _, ok := p.facts[v.ID]; ok {
		return repo.ErrVersionConflict
	}
	if err := logic.Validate(*v, replaces, p.active()); err != nil {
		return err
	}
	if replaces != "" {
		prev := p.facts[replaces]
		prev.IsActive = false
		prev.ReplacedBy = v.ID
		p.facts[replaces] = prev
	}
	p.facts[v.ID] = cloneFact(*v)
	return nil
}

func (r preferences) ForgetVersion(ctx context.Context, id int64, key string) (*entity.Preference, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(id)
	if !p.facts[key].IsActive {
		return nil, repo.ErrPreferenceNotFound
	}
	delete(p.facts, key)
	for k, v := range p.facts {
		if v.ReplacedBy == key {
			v.IsActive = true
			v.ReplacedBy = ""
			p.facts[k] = v
			out := cloneFact(v)
			return &out, nil
		}
	}
	return nil, nil
}

func (r preferences) DeleteFact(ctx context.Context, id int64, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.profile(id)
	found := false
	for k, v := range p.facts {
		if v.FactKey == key {
			delete(p.facts, k)
			found = true
		}
	}
	if !found {
		return repo.ErrPreferenceNotFound
	}
	return nil
}
