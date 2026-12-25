package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/skyoo2003/kvs/internal/bytetext"
	"github.com/skyoo2003/kvs/internal/resp"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// respCodec persists the value types the RESP commands store. It lives here rather than beside
// the log because those types are unexported: the root package cannot encode what it cannot
// name.
type respCodec struct{}

// respStored tags an encoded value with the Redis type it came from, which is what tells the
// decoder which container to rebuild. TYPE already derives that name from the dynamic type, so
// the log reuses the same names rather than inventing a second vocabulary for the same things.
type respStored struct {
	Type  string      `json:"type"`
	Value interface{} `json:"value"`
}

func (respCodec) Encode(value interface{}) ([]byte, error) {
	stored := respStored{Type: respTypeName(value)}

	switch typed := value.(type) {
	case string:
		stored.Value = bytetext.Escape(typed)
	case *respList:
		// live() rather than the backing array: the space a list reserves at its head is an
		// allocation strategy, not data, and it costs nothing to rebuild.
		stored.Value = respMapTexts(typed.live(), bytetext.Escape)
	case map[string]string:
		stored.Value = respMapHash(typed, bytetext.Escape)
	case map[string]struct{}:
		// Sorted, so that rewriting a set nobody changed produces the bytes it produced last
		// time.
		stored.Value = respMapTexts(slices.Sorted(maps.Keys(typed)), bytetext.Escape)
	case *respZSet:
		// Only the scores. The member order a sorted set caches is derived from them, so it
		// is rebuilt by the first range query after a restart.
		stored.Value = respEncodeScores(typed.members())
	default:
		return nil, fmt.Errorf("%w: %T", kvs.ErrUnsupportedValue, value)
	}

	data, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", stored.Type, err)
	}

	return data, nil
}

// Clone defers to the copy the commands already use when they need a value they can change
// without disturbing the one in the store.
func (respCodec) Clone(value interface{}) interface{} {
	return respCloneValue(value)
}

func (respCodec) Decode(data []byte) (interface{}, error) {
	var stored struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, fmt.Errorf("decode stored value: %w", err)
	}

	switch stored.Type {
	case respTypeString:
		text, err := respDecode[string](stored.Value, stored.Type)
		if err != nil {
			return nil, err
		}

		return bytetext.Unescape(text), nil
	case respTypeHash:
		hash, err := respDecode[map[string]string](stored.Value, stored.Type)
		if err != nil {
			return nil, err
		}

		return respMapHash(hash, bytetext.Unescape), nil
	case respTypeList:
		values, err := respDecode[[]string](stored.Value, stored.Type)
		if err != nil {
			return nil, err
		}

		return newRESPList(respMapTexts(values, bytetext.Unescape)), nil
	case respTypeSet:
		members, err := respDecode[[]string](stored.Value, stored.Type)
		if err != nil {
			return nil, err
		}

		set := make(map[string]struct{}, len(members))
		for _, member := range members {
			set[bytetext.Unescape(member)] = struct{}{}
		}

		return set, nil
	case respTypeZSet:
		scores, err := respDecode[map[string]respScore](stored.Value, stored.Type)
		if err != nil {
			return nil, err
		}

		zset := newRESPZSet()
		for member, score := range scores {
			zset.set(bytetext.Unescape(member), float64(score))
		}

		return zset, nil
	}

	return nil, fmt.Errorf("%w: %q", kvs.ErrUnsupportedValue, stored.Type)
}

func respDecode[T any](raw json.RawMessage, name string) (T, error) {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, fmt.Errorf("decode %s: %w", name, err)
	}

	return value, nil
}

// respMapTexts returns texts with convert applied to each, and texts itself when that changes nothing.
func respMapTexts(texts []string, convert func(string) string) []string {
	converted := texts
	for i, text := range texts {
		if next := convert(text); next != text {
			if &converted[0] == &texts[0] {
				converted = slices.Clone(texts)
			}
			converted[i] = next
		}
	}

	return converted
}

// respMapHash is respMapTexts for the fields and values of a hash.
func respMapHash(hash map[string]string, convert func(string) string) map[string]string {
	for field, value := range hash {
		if convert(field) == field && convert(value) == value {
			continue
		}

		converted := make(map[string]string, len(hash))
		for field, value := range hash {
			converted[convert(field)] = convert(value)
		}

		return converted
	}

	return hash
}

// respEncodeScores gives JSON the scores as they are when it can take them, which is far cheaper than
// going through respScore for each.
func respEncodeScores(scores map[string]float64) interface{} {
	for member, score := range scores {
		if !math.IsInf(score, 0) && bytetext.Escape(member) == member {
			continue
		}

		converted := make(map[string]respScore, len(scores))
		for member, score := range scores {
			converted[bytetext.Escape(member)] = respScore(score)
		}

		return converted
	}

	return scores
}

// respScore is a score in JSON, which has no number for the infinities. They are written as text.
type respScore float64

func (s respScore) MarshalJSON() ([]byte, error) {
	if math.IsInf(float64(s), 0) {
		return []byte(`"` + resp.FormatFloat(float64(s)) + `"`), nil
	}

	data, err := json.Marshal(float64(s))
	if err != nil {
		return nil, fmt.Errorf("encode score: %w", err)
	}

	return data, nil
}

func (s *respScore) UnmarshalJSON(data []byte) error {
	score, err := strconv.ParseFloat(strings.Trim(string(data), `"`), 64)
	if err != nil {
		return fmt.Errorf("decode score: %w", err)
	}
	*s = respScore(score)

	return nil
}
