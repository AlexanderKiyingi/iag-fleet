package models

import "encoding/json"

// DeskRecord is one row of the Fleet desk's own lists (0084). Kind says which
// list; Data holds the form's fields as they were typed.
type DeskRecord struct {
	ID        string     `json:"id"        db:"id" dbcast:"uuid"`
	Kind      string     `json:"kind"      db:"kind"`
	Data      DeskFields `json:"data"      db:"data"`
	CreatedAt string     `json:"createdAt" db:"created_at" dbcast:"timestamptz" dbdefault:"true"`
	UpdatedAt string     `json:"updatedAt" db:"updated_at" dbcast:"timestamptz" dbdefault:"true"`
}

func (r DeskRecord) GetID() string    { return r.ID }
func (r *DeskRecord) SetID(id string) { r.ID = id }

// DeskFields are a form's fields by name.
type DeskFields map[string]string

// UnmarshalJSON replaces the fields whole. Decoding into a map that already
// holds something would otherwise keep every key the caller left out, so a
// PATCH could never remove one.
func (f *DeskFields) UnmarshalJSON(b []byte) error {
	var next map[string]string
	if err := json.Unmarshal(b, &next); err != nil {
		return err
	}
	*f = next
	return nil
}
