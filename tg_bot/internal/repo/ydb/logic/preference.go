package logic

import (
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
)

// Validate in the same serializable transaction that retires the previous
// version. A stale correction must never overwrite a newer active version.
func Validate(p entity.Preference, replaces string, active []entity.Preference) error {
	if p.ID == "" || p.FactKey == "" || !p.IsActive || p.SourceRef == "" || p.CreatedAt.IsZero() || p.Value == "" {
		return repo.ErrVersionConflict
	}
	switch p.Category {
	case entity.Hall, entity.Table, entity.Time, entity.Menu:
	default:
		return repo.ErrVersionConflict
	}
	valid := replaces == "" && p.Version == 1
	for _, old := range active {
		if old.ID == p.ID {
			return repo.ErrVersionConflict
		}
		if old.ID == replaces {
			valid = old.FactKey == p.FactKey && p.Version == old.Version+1 && old.Category == p.Category
			continue
		}
		if old.FactKey == p.FactKey || old.Category == p.Category && (p.Category != entity.Menu || old.NormKey != "" && old.NormKey == p.NormKey) {
			return repo.ErrVersionConflict
		}
	}
	if !valid {
		return repo.ErrVersionConflict
	}
	return nil
}
