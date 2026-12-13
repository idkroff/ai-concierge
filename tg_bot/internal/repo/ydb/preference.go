package ydb

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"tg_bot/internal/domain/entity"
	"tg_bot/internal/domain/repo"
	"tg_bot/internal/repo/ydb/logic"

	"github.com/ydb-platform/ydb-go-sdk/v3/table/result"
	"github.com/ydb-platform/ydb-go-sdk/v3/table/types"
)

type PreferenceRepository struct{ c *Client }

// The Go matcher consumes raw little-endian IEEE-754 vectors. Embeddings live
// on the same row as their source and are deleted in the same transaction.
func encode(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func decode(b []byte) ([]float32, error) {
	if len(b)%4 != 0 {
		return nil, errors.New("invalid preference embedding")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v, nil
}

const prefQuery = "SELECT user_id,pref_id,fact_key,version,category,`value`,value_normalized,norm_key,embedding," +
	"source_type,source_ref,source_quote,is_active,replaced_by,created_at,started_at FROM preferences WHERE user_id=$user_id AND deleted_at IS NULL"
const livePrefs = prefQuery + " AND is_active"

func preferenceRow(r result.Result) (p entity.Preference, err error) {
	var vec []byte
	var cat string
	err = r.ScanWithDefaults(&p.UserID, &p.ID, &p.FactKey, &p.Version, &cat, &p.Value, &p.ValueNormalized, &p.NormKey, &vec,
		&p.SourceType, &p.SourceRef, &p.SourceQuote, &p.IsActive, &p.ReplacedBy, &p.CreatedAt, &p.StartedAt)
	if err == nil {
		p.Embedding, err = decode(vec)
	}
	p.Category = entity.PrefCategory(cat)
	return p, err
}

func (r *PreferenceRepository) ListActive(ctx context.Context, id int64) ([]entity.Preference, error) {
	return read(ctx, r.c, livePrefs+" ORDER BY category,created_at,pref_id;", uid(id), preferenceRow)
}

func (r *PreferenceRepository) ListActiveByCategory(ctx context.Context, id int64, cats ...entity.PrefCategory) ([]entity.Preference, error) {
	rows, err := r.ListActive(ctx, id)
	if err != nil || len(cats) == 0 {
		return rows, err
	}
	return slices.DeleteFunc(rows, func(p entity.Preference) bool { return !slices.Contains(cats, p.Category) }), nil
}

func (r *PreferenceRepository) Get(ctx context.Context, id int64, key string) (*entity.Preference, error) {
	p := uid(id)
	p["key"] = text(key)
	rows, err := read(ctx, r.c, livePrefs+" AND pref_id=$key;", p, preferenceRow)
	return first(rows, err, repo.ErrPreferenceNotFound)
}

func (r *PreferenceRepository) AddVersion(ctx context.Context, p *entity.Preference, replaces string) error {
	if p == nil {
		return repo.ErrPreferenceNotFound
	}
	return r.c.write(ctx, func(tx transaction) error {
		if err := tx.guard(p.UserID, p.StartedAt, p.CreatedAt); err != nil {
			return err
		}
		var active []entity.Preference
		err := tx.run(livePrefs+";", uid(p.UserID), func(res result.Result) error {
			old, err := preferenceRow(res)
			if err == nil {
				active = append(active, old)
			}
			return err
		})
		if err != nil {
			return err
		}
		if err := logic.Validate(*p, replaces, active); err != nil {
			return err
		}
		if replaces != "" {
			params := uid(p.UserID)
			params["old_id"] = text(replaces)
			params["new_id"] = text(p.ID)
			if err := tx.exec("UPDATE preferences SET is_active=false, replaced_by=$new_id WHERE user_id=$user_id AND pref_id=$old_id;", params); err != nil {
				return err
			}
		}
		return tx.save("INSERT", "preferences", args{
			"user_id": types.Int64Value(p.UserID), "pref_id": text(p.ID), "fact_key": text(p.FactKey), "version": types.Uint32Value(p.Version),
			"category": text(string(p.Category)), "value": text(p.Value), "value_normalized": text(p.ValueNormalized), "norm_key": text(p.NormKey),
			"embedding": types.BytesValue(encode(p.Embedding)), "source_type": text(p.SourceType), "source_ref": text(p.SourceRef),
			"source_quote": text(p.SourceQuote), "is_active": types.BoolValue(true), "replaced_by": text(""),
			"created_at": timestamp(p.CreatedAt), "started_at": timestamp(p.StartedAt),
		})
	})
}

func (r *PreferenceRepository) ForgetVersion(ctx context.Context, id int64, key string) (*entity.Preference, error) {
	var previous *entity.Preference
	err := r.c.write(ctx, func(tx transaction) error {
		previous = nil
		p := uid(id)
		p["key"] = text(key)
		found := false
		var current entity.Preference
		err := tx.run(prefQuery+" AND (pref_id=$key OR replaced_by=$key);", p, func(res result.Result) error {
			row, err := preferenceRow(res)
			if err != nil {
				return err
			}
			if row.ID == key && row.IsActive {
				found = true
				current = row
			} else if row.ReplacedBy == key {
				previous = &row
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !found {
			return repo.ErrPreferenceNotFound
		}
		if previous != nil {
			if previous.FactKey != current.FactKey || previous.Version+1 != current.Version {
				return repo.ErrVersionConflict
			}
			previous.IsActive = true
			previous.ReplacedBy = ""
			params := uid(id)
			params["prev"] = text(previous.ID)
			if err := tx.exec("UPDATE preferences SET is_active=true,replaced_by=''u WHERE user_id=$user_id AND pref_id=$prev;", params); err != nil {
				return err
			}
		}
		return tx.exec("DELETE FROM preferences WHERE user_id=$user_id AND pref_id=$key;", p)
	})
	if err != nil {
		return nil, err
	}
	return previous, nil
}

func (r *PreferenceRepository) DeleteFact(ctx context.Context, id int64, factKey string) error {
	return r.c.write(ctx, func(tx transaction) error {
		p := uid(id)
		p["key"] = text(factKey)
		found := false
		err := tx.run("SELECT pref_id FROM preferences WHERE user_id=$user_id AND fact_key=$key AND is_active AND deleted_at IS NULL;", p, func(result.Result) error { found = true; return nil })
		if err != nil {
			return err
		}
		if !found {
			return repo.ErrPreferenceNotFound
		}
		return tx.exec("DELETE FROM preferences WHERE user_id=$user_id AND fact_key=$key;", p)
	})
}
