// Package catalog persists the declarative application template catalog in
// the catalog_templates table. Built-in templates are seeded idempotently on
// startup and can be overridden, disabled or reset by instance administrators;
// custom templates are created through the admin CRUD RPCs. The package is a
// business domain: it stores the canonical declarative spec as JSONB and
// always validates specs through internal/lib/catalog before persisting.
package catalog

import (
	"time"

	"github.com/yumme-dev/yumme/internal/lib/catalog"
)

// Source values stored in catalog_templates.source.
const (
	// SourceBuiltin marks rows seeded from catalog.Builtins(); they can be
	// edited, disabled or reset, but never deleted.
	SourceBuiltin = "BUILTIN"
	// SourceCustom marks rows created through the admin CRUD RPCs; they can
	// be deleted like any operator-owned resource.
	SourceCustom = "CUSTOM"
)

// MaxSpecTextBytes bounds the declarative spec text accepted from callers.
const MaxSpecTextBytes = 64 << 10

// Entry is the public read view of one catalog_templates row. Spec is the
// validated declarative template and SpecJSON its canonical compact JSON
// encoding; both are always present for a valid row.
type Entry struct {
	ID        string
	Slug      string
	Source    string
	Enabled   bool
	SortOrder int32
	Revision  int64
	Spec      catalog.Template
	SpecJSON  string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// templateRecord maps the catalog_templates row. spec holds the canonical
// compact JSON produced by catalog.MarshalSpecJSON; the database CHECK only
// requires a JSON object while validation happens in the domain before write.
type templateRecord struct {
	ID        int64     `gorm:"column:id;primaryKey;autoIncrement"`
	Slug      string    `gorm:"column:slug"`
	Source    string    `gorm:"column:source"`
	Category  string    `gorm:"column:category"`
	Name      string    `gorm:"column:name"`
	Summary   string    `gorm:"column:summary"`
	Enabled   bool      `gorm:"column:enabled"`
	SortOrder int32     `gorm:"column:sort_order"`
	Spec      []byte    `gorm:"type:jsonb"`
	Revision  int64     `gorm:"column:revision"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
	CreatedBy *int64    `gorm:"column:created_by;default:null"`
	UpdatedBy *int64    `gorm:"column:updated_by;default:null"`
}

func (templateRecord) TableName() string { return "catalog_templates" }

// entry projects a row onto the public view. Spec is re-validated through
// UnmarshalSpecJSON so every returned entry is deployable as-is, and SpecJSON
// is re-marshalled to the canonical compact JSON: PostgreSQL jsonb normalizes
// stored text (key order and spacing), so the raw column bytes are not
// guaranteed to equal the canonical encoding that was written.
func entry(record templateRecord) (Entry, error) {
	spec, err := catalog.UnmarshalSpecJSON(record.Spec)
	if err != nil {
		return Entry{}, err
	}
	canonical, err := catalog.MarshalSpecJSON(spec)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ID:        record.Slug,
		Slug:      record.Slug,
		Source:    record.Source,
		Enabled:   record.Enabled,
		SortOrder: record.SortOrder,
		Revision:  record.Revision,
		Spec:      spec,
		SpecJSON:  string(canonical),
		CreatedAt: record.CreatedAt,
		UpdatedAt: record.UpdatedAt,
	}, nil
}
