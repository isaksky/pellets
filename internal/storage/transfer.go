package storage

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"pellets/internal/domain"
)

const (
	// TransferApplicationID is the dedicated 32-bit SQLite PRAGMA application_id
	// ('P','L','T','R' = 0x504C5452) for portable Pellets transfer snapshots.
	TransferApplicationID uint32 = 0x504C5452

	// TransferFormatVersion is the transfer SQLite schema/format version stored
	// in both PRAGMA user_version and manifest.format_version.
	TransferFormatVersion = 1
)

// TransferSelectionMode distinguishes whole-project exports from partial
// group/pellet selections.
type TransferSelectionMode string

const (
	TransferSelectionAll     TransferSelectionMode = "all"
	TransferSelectionPartial TransferSelectionMode = "partial"
)

// TransferManifest records top-level provenance and numbering metadata for one
// portable transfer file.
type TransferManifest struct {
	ExportUUID       string                `json:"export_uuid"`
	FormatVersion    int                   `json:"format_version"`
	ExportedAt       time.Time             `json:"exported_at"`
	SourceCode       string                `json:"source_code"`
	SelectionMode    TransferSelectionMode `json:"selection_mode"`
	NextPelletNumber *int64                `json:"next_pellet_number,omitempty"`
}

// TransferGroup is one portable project group with a file-local positive key.
type TransferGroup struct {
	GroupKey int64  `json:"group_key"`
	Name     string `json:"name"`
	Context  string `json:"context"`
}

// TransferPellet is one portable pellet record without workspace ownership,
// local implementation revision, or live database rowids.
type TransferPellet struct {
	SourceNumber    int64               `json:"source_number"`
	GroupKey        *int64              `json:"group_key,omitempty"`
	Kind            domain.PelletKind   `json:"kind"`
	Title           string              `json:"title"`
	Description     string              `json:"description"`
	ExternalID      *string             `json:"external_id,omitempty"`
	Model           *string             `json:"model,omitempty"`
	ReasoningEffort *string             `json:"reasoning_effort,omitempty"`
	Status          domain.PelletStatus `json:"status"`
	ActiveRank      *int64              `json:"active_rank,omitempty"`
	ReviewRemoved   bool                `json:"review_removed"`
	CreatedAt       time.Time           `json:"created_at"`
	UpdatedAt       time.Time           `json:"updated_at"`
	CompletedAt     *time.Time          `json:"completed_at,omitempty"`
}

// TransferTarget is one ordered review-checkpoint target snapshot row.
type TransferTarget struct {
	CheckpointNumber  int64   `json:"checkpoint_number"`
	Ordinal           int64   `json:"ordinal"`
	TargetNumber      int64   `json:"target_number"`
	TargetMissing     bool    `json:"target_missing"`
	SelectedReference string  `json:"selected_reference"`
	Title             string  `json:"title"`
	Description       string  `json:"description"`
	ExternalID        *string `json:"external_id,omitempty"`
	GroupName         *string `json:"group_name,omitempty"`
}

// TransferSnapshot is the complete validated contents of a portable SQLite
// transfer file. Digest is the lowercase SHA-256 hex digest when read from disk.
type TransferSnapshot struct {
	Digest   string           `json:"digest,omitempty"`
	Manifest TransferManifest `json:"manifest"`
	Aliases  []string         `json:"aliases"`
	Groups   []TransferGroup  `json:"groups"`
	Pellets  []TransferPellet `json:"pellets"`
	Targets  []TransferTarget `json:"targets"`
}

// ExportSelection specifies which records to include from one source project.
type ExportSelection struct {
	All            bool
	Groups         []string
	Pellets        []domain.PelletReference
	IncludeTargets bool
}

// ExportProjectSelector identifies the single source project for an export
// inside the same consistent SQLite read snapshot.
type ExportProjectSelector struct {
	Code         string
	GitCommonDir *domain.LocalPath
}

type ExportStatusCounts struct {
	Open       int `json:"open"`
	InProgress int `json:"in_progress"`
	Closed     int `json:"closed"`
	MaybeLater int `json:"maybe_later"`
}

type ExportKindCounts struct {
	Ordinary         int `json:"ordinary"`
	ReviewCheckpoint int `json:"review_checkpoint"`
}

type ExportGroupSummary struct {
	Name         string   `json:"name"`
	ContextBytes int      `json:"context_bytes"`
	MemberCount  int      `json:"member_count"`
	Explicit     bool     `json:"explicit"`
	CarriedBy    []string `json:"carried_by,omitempty"`
}

type ExportPrivateContext struct {
	Group        string   `json:"group"`
	ContextBytes int      `json:"context_bytes"`
	Implicit     bool     `json:"implicit"`
	CarriedBy    []string `json:"carried_by,omitempty"`
}

type ExportOmittedTarget struct {
	Target      string   `json:"target"`
	Checkpoints []string `json:"checkpoints"`
}

type ExportUnresolvedMention struct {
	Reference string   `json:"reference"`
	Tokens    []string `json:"tokens"`
	Sources   []string `json:"sources"`
}

// ExportPlan is the complete consistent read snapshot and computed summary
// produced for both dry runs and actual file exports.
type ExportPlan struct {
	Snapshot           TransferSnapshot
	CountsByStatus     ExportStatusCounts
	CountsByKind       ExportKindCounts
	MissingTargetCount int
	Groups             []ExportGroupSummary
	AddedTargets       []string
	OmittedTargets     []ExportOmittedTarget
	UnresolvedMentions []ExportUnresolvedMention
	PrivateContext     []ExportPrivateContext
	Warnings           []string
}

// TransferExporter reads one consistent export snapshot from a live Pellets
// SQLite database without mutating it.
type TransferExporter interface {
	PlanExport(ctx context.Context, project ExportProjectSelector, selection ExportSelection) (ExportPlan, error)
	Close() error
}

// NewTransferUUID generates a canonical lowercase RFC 4122 version-4 UUID using
// only the Go standard library.
func NewTransferUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// IsCanonicalTransferUUID reports whether value is a canonical 36-character
// lowercase hyphenated UUID (8-4-4-4-12 lowercase hex).
func IsCanonicalTransferUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := value[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
