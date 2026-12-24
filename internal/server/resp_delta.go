package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

var errRESPDeltaMismatch = errors.New("the change does not fit the value it was made to")

// respDelta is what one command did to a collection, for the log to hold in place of the whole of it.
// A command fills in the fields for its own type and leaves the rest empty.
type respDelta struct {
	// A list loses elements at its ends, then gains some there, each in the order the push commands
	// take them. Items are the elements replaced where they stand, by index from the head.
	DropFront int            `json:"drop_front,omitempty"`
	DropBack  int            `json:"drop_back,omitempty"`
	PushFront []string       `json:"push_front,omitempty"`
	PushBack  []string       `json:"push_back,omitempty"`
	Items     map[int]string `json:"items,omitempty"`

	// Add holds the elements a set gained, or the fields a hash did, each followed by its value. In a
	// sorted set each has its score at the same index of Scores. Remove is for all three.
	Add    []string  `json:"add,omitempty"`
	Scores []float64 `json:"scores,omitempty"`
	Remove []string  `json:"remove,omitempty"`
}

// encode renders the change, or gives nil when the log has to take the whole value. That goes for one
// with bytes that are not UTF-8 too: JSON replaces those, and a name changed that way might remove or
// overwrite a different element.
func (d *respDelta) encode() []byte {
	if d == nil || !d.isUTF8() {
		return nil
	}

	data, err := json.Marshal(d)
	if err != nil {
		return nil
	}

	return data
}

func (d *respDelta) isUTF8() bool {
	for _, list := range [][]string{d.PushFront, d.PushBack, d.Add, d.Remove} {
		for _, text := range list {
			if !utf8.ValidString(text) {
				return false
			}
		}
	}
	for _, text := range d.Items {
		if !utf8.ValidString(text) {
			return false
		}
	}

	return true
}

// ApplyDelta makes a logged change to the collection it was made to.
func (respCodec) ApplyDelta(value interface{}, data []byte) (interface{}, error) {
	var delta respDelta
	if err := json.Unmarshal(data, &delta); err != nil {
		return nil, fmt.Errorf("decode change: %w", err)
	}

	switch stored := value.(type) {
	case *respList:
		return stored, delta.applyToList(stored)
	case map[string]string:
		for _, field := range delta.Remove {
			delete(stored, field)
		}
		if len(delta.Add)%2 != 0 {
			return nil, errRESPDeltaMismatch
		}
		for i := 0; i < len(delta.Add); i += 2 {
			stored[delta.Add[i]] = delta.Add[i+1]
		}
	case map[string]struct{}:
		for _, member := range delta.Remove {
			delete(stored, member)
		}
		for _, member := range delta.Add {
			stored[member] = struct{}{}
		}
	case *respZSet:
		for _, member := range delta.Remove {
			stored.remove(member)
		}
		if len(delta.Add) != len(delta.Scores) {
			return nil, errRESPDeltaMismatch
		}
		for i, member := range delta.Add {
			stored.set(member, delta.Scores[i])
		}
	default:
		return nil, fmt.Errorf("%w: %T", kvs.ErrUnsupportedValue, value)
	}

	return value, nil
}

func (d *respDelta) applyToList(list *respList) error {
	if d.DropFront < 0 || d.DropBack < 0 || d.DropFront > list.len() || d.DropBack > list.len()-d.DropFront {
		return errRESPDeltaMismatch
	}
	list.popFront(d.DropFront)
	list.popBack(d.DropBack)
	list.pushFront(d.PushFront)
	list.pushBack(d.PushBack)

	for index, item := range d.Items {
		if index < 0 || index >= list.len() {
			return errRESPDeltaMismatch
		}
		list.set(index, item)
	}

	return nil
}
