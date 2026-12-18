package todo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

type handOnDigest struct {
	TargetBoss  string `json:"target_boss"`
	BriefSHA256 string `json:"brief_sha256"`
	Revision    int    `json:"revision"`
}

type contentHashPayload struct {
	V          int           `json:"v"`
	ID         int           `json:"id"`
	UID        string        `json:"uid,omitempty"`
	Text       string        `json:"text"`
	Details    string        `json:"details"`
	Context    []string      `json:"context"`
	Link       string        `json:"link"`
	On         string        `json:"on"`
	Session    *Session      `json:"session,omitempty"`
	Options    []string      `json:"options"`
	HandOn     *handOnDigest `json:"hand_on,omitempty"`
	ClearOffer bool          `json:"clear_offer,omitempty"`
	Type       string        `json:"type"`
	Priority   string        `json:"priority"`
	StartAt    int64         `json:"start_at"`
	Due        int64         `json:"due"`
	Until      int64         `json:"until"`
	DoneOn     string        `json:"done_on"`
	Ends       string        `json:"ends"`
	PartOf     int           `json:"part_of"`
	For        int           `json:"for"`
	Origin     *Origin       `json:"origin,omitempty"`
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func digestHandOn(h *HandOnSpec) *handOnDigest {
	if h == nil {
		return nil
	}
	return &handOnDigest{
		TargetBoss:  h.TargetBoss,
		BriefSHA256: h.BriefSHA256,
		Revision:    h.Revision,
	}
}

func marshalContentHash(p contentHashPayload) string {
	data, err := json.Marshal(p)
	if err != nil {
		panic(err) // fixed JSON-serializable struct
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ContentHash returns the full 64-hex SHA-256 hash of it's canonical content fields.
// Transient/computed state (Started, StartLate, Doing, Check, Status, Column, PRState, WaitsOn)
// is intentionally excluded and checked separately under the list lock.
func ContentHash(it Item) string {
	return marshalContentHash(contentHashPayload{
		V:          1,
		ID:         it.ID,
		UID:        it.UID,
		Text:       it.Text,
		Details:    it.Details,
		Context:    nonNilSlice(it.Context),
		Link:       it.Link,
		On:         it.On,
		Session:    it.Session,
		Options:    nonNilSlice(it.Options),
		HandOn:     digestHandOn(it.HandOn),
		ClearOffer: it.ClearOffer,
		Type:       it.Type,
		Priority:   it.Priority,
		StartAt:    it.StartAt,
		Due:        it.Due,
		Until:      it.Until,
		DoneOn:     it.DoneOn,
		Ends:       it.Ends,
		PartOf:     it.PartOf,
		For:        it.For,
		Origin:     it.Origin.clone(),
	})
}

// ContentHash returns the same canonical 64-hex SHA-256 hash as ContentHash(Item).
func (sh Shown) ContentHash() string {
	return marshalContentHash(contentHashPayload{
		V:          1,
		ID:         sh.ID,
		UID:        sh.UID,
		Text:       sh.Text,
		Details:    sh.Details,
		Context:    nonNilSlice(sh.Context),
		Link:       sh.Link,
		On:         sh.On,
		Session:    sh.Session,
		Options:    nonNilSlice(sh.Options),
		HandOn:     digestHandOn(sh.HandOn),
		ClearOffer: sh.ClearOffer,
		Type:       sh.Type,
		Priority:   sh.Priority,
		StartAt:    sh.StartAt,
		Due:        sh.Due,
		Until:      sh.Until,
		DoneOn:     sh.DoneOn,
		Ends:       sh.Ends,
		PartOf:     sh.PartOf,
		For:        sh.For,
		Origin:     sh.Origin.clone(),
	})
}

// resolveItemPartOf fills derived PartOf the same way Store.Read does when computing ContentHash.
func resolveItemPartOf(items []Item, it Item) Item {
	if it.PartOf == 0 {
		it.PartOf = partner(items, it.ID)
	}
	return it
}
