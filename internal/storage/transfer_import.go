package storage

import (
	"context"
	"time"

	"pellets/internal/domain"
)

// ImportGroupRule pairs an exact incoming group name with either a new unused
// destination name (--rename-group) or an existing destination group name
// (--use-group).
type ImportGroupRule struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// ImportRefRule maps one omitted source pellet reference (canonical or alias
// spelling) to one existing destination pellet reference (--map-ref).
type ImportRefRule struct {
	Old      domain.PelletReference `json:"old"`
	Existing domain.PelletReference `json:"existing"`
}

// ImportOptions contains the user-supplied planning and resolution flags for
// `pl import FILE`.
type ImportOptions struct {
	PreserveNumbers bool
	RenameGroups    []ImportGroupRule
	UseGroups       []ImportGroupRule
	MapRefs         []ImportRefRule
	LiteralMatchIDs []string
	LiteralRefs     bool
	KeepUnmapped    bool
	CopyAgain       bool
}

// ImportResolvedMapRef records one validated canonical --map-ref rule.
type ImportResolvedMapRef struct {
	SourceNumber      int64  `json:"source_number"`
	SourceID          string `json:"source_id"`
	DestinationNumber int64  `json:"destination_number"`
	DestinationID     string `json:"destination_id"`
}

// ImportResolvedOptions records the canonicalized, deterministically sorted
// option set bound into the preview and its plan token.
type ImportResolvedOptions struct {
	PreserveNumbers bool                   `json:"preserve_numbers"`
	CopyAgain       bool                   `json:"copy_again"`
	LiteralRefs     bool                   `json:"literal_refs"`
	KeepUnmapped    bool                   `json:"keep_unmapped"`
	RenameGroups    []ImportGroupRule      `json:"rename_groups"`
	UseGroups       []ImportGroupRule      `json:"use_groups"`
	MapRefs         []ImportResolvedMapRef `json:"map_refs"`
	LiteralMatchIDs []string               `json:"literal_match_ids"`
}

// ImportDestinationGroup captures one existing group in the destination project
// inside the planning read snapshot.
type ImportDestinationGroup struct {
	ID       int64
	Name     string
	Context  string
	Revision int64
}

// ImportReferencedPellet captures the authoritative live row state of a pellet
// in the destination database referenced by --map-ref or matched by an omitted
// source reference spelling.
type ImportReferencedPellet struct {
	ProjectID              int64
	ProjectCode            string
	Number                 int64
	Kind                   domain.PelletKind
	Status                 domain.PelletStatus
	ImplementationRevision int64
	UpdatedAt              time.Time
}

// ImportDestinationState holds all consistent read-only facts from the
// destination database needed to build a deterministic import plan.
type ImportDestinationState struct {
	DatabaseID           string
	ProjectID            int64
	ProjectCode          string
	Aliases              []string
	NextPelletNumber     int64
	ExistingPelletCount  int
	ExistingActiveCount  int
	ExistingMaxPriority  *int64
	Groups               []ImportDestinationGroup
	PriorImportCount     int
	PriorFileDigest      string
	LatestPriorPlanToken string

	// CodeToProject maps any project canonical code or redirect in the
	// destination database that appeared in scanned source text or --map-ref
	// targets to its live (project_id, canonical_code).
	CodeToProject map[string]ImportCodeTarget

	// LivePellets maps (project_id, number) -> authoritative live pellet state
	// for any existing pellet checked by --map-ref or omitted reference lookups.
	LivePellets map[ImportPelletKey]ImportReferencedPellet
}

// ImportCodeTarget identifies a live project resolved from a canonical code or
// redirect in the destination database.
type ImportCodeTarget struct {
	ProjectID   int64
	ProjectCode string
}

// ImportPelletKey uniquely identifies a pellet in the destination database.
type ImportPelletKey struct {
	ProjectID int64
	Number    int64
}

// ImportPelletMapping maps one incoming source pellet to its allocated
// destination identity.
type ImportPelletMapping struct {
	SourceNumber      int64               `json:"source_number"`
	SourceID          string              `json:"source_id"`
	DestinationNumber int64               `json:"destination_number"`
	DestinationID     string              `json:"destination_id"`
	Kind              domain.PelletKind   `json:"kind"`
	SourceStatus      domain.PelletStatus `json:"source_status"`
	DestinationStatus domain.PelletStatus `json:"destination_status"`
	GroupName         *string             `json:"group_name,omitempty"`
	ActiveRank        *int64              `json:"active_rank,omitempty"`
	ReviewRemoved     bool                `json:"review_removed,omitempty"`
}

// ImportReservation records a reserved unused destination number for a purged
// (missing) review target when missing-target transfers are enabled.
type ImportReservation struct {
	SourceNumber      int64  `json:"source_number"`
	SourceID          string `json:"source_id"`
	DestinationNumber int64  `json:"destination_number"`
	DestinationID     string `json:"destination_id"`
}

type ImportGroupAction string

const (
	ImportGroupCreate      ImportGroupAction = "create"
	ImportGroupRename      ImportGroupAction = "rename"
	ImportGroupUseExisting ImportGroupAction = "use_existing"
	ImportGroupConflict    ImportGroupAction = "conflict"
)

// ImportGroupResolution describes how one incoming group resolves in the
// destination project.
type ImportGroupResolution struct {
	GroupKey                 int64             `json:"group_key"`
	SourceName               string            `json:"source_name"`
	DestinationName          string            `json:"destination_name"`
	DestinationGroupID       *int64            `json:"destination_group_id,omitempty"`
	Action                   ImportGroupAction `json:"action"`
	MemberCount              int               `json:"member_count"`
	IncomingContextBytes     int               `json:"incoming_context_bytes"`
	RewrittenContextBytes    int               `json:"rewritten_context_bytes"`
	ExistingGroupID          *int64            `json:"existing_group_id,omitempty"`
	ExistingRevision         *int64            `json:"existing_revision,omitempty"`
	ExistingContextBytes     *int              `json:"existing_context_bytes,omitempty"`
	ContextDiff              string            `json:"context_diff,omitempty"`
	DiscardedIncomingContext bool              `json:"discarded_incoming_context,omitempty"`
	DiscardedContextBytes    int               `json:"discarded_context_bytes,omitempty"`

	// RewrittenContext holds the post-substitution context for created/renamed
	// groups (not serialized to CLI JSON; used by apply and token hashing).
	RewrittenContext string `json:"-"`
}

// ImportQueueItem describes one incoming active pellet appended to the
// destination queue tail in source priority order.
type ImportQueueItem struct {
	SourceID          string              `json:"source_id"`
	DestinationID     string              `json:"destination_id"`
	ActiveRank        int64               `json:"active_rank"`
	Kind              domain.PelletKind   `json:"kind"`
	SourceStatus      domain.PelletStatus `json:"source_status"`
	DestinationStatus domain.PelletStatus `json:"destination_status"`
	Ready             *bool               `json:"ready,omitempty"`
}

// ImportQueuePlan summarizes how the import affects the destination queue.
type ImportQueuePlan struct {
	ExistingActiveCount int               `json:"existing_active_count"`
	AppendedActiveCount int               `json:"appended_active_count"`
	RebalanceRequired   bool              `json:"rebalance_required"`
	ClosedCount         int               `json:"closed_count"`
	MaybeLaterCount     int               `json:"maybe_later_count"`
	RemovedReviewCount  int               `json:"removed_review_count"`
	AppendedOrder       []ImportQueueItem `json:"appended_order"`
}

// ImportLifecycleChange records a portable lifecycle normalization performed on
// import (such as importing an in_progress pellet as open without ownership).
type ImportLifecycleChange struct {
	SourceID         string              `json:"source_id"`
	DestinationID    string              `json:"destination_id"`
	FromStatus       domain.PelletStatus `json:"from_status"`
	ToStatus         domain.PelletStatus `json:"to_status"`
	OwnershipCleared bool                `json:"ownership_cleared"`
	Reason           string              `json:"reason"`
}

// ImportCheckpointTargetPlan describes one remapped review checkpoint target.
type ImportCheckpointTargetPlan struct {
	Ordinal                      int64                `json:"ordinal"`
	SourceTargetNumber           int64                `json:"source_target_number"`
	SourceTargetID               string               `json:"source_target_id"`
	DestinationTargetNumber      int64                `json:"destination_target_number"`
	DestinationTargetID          string               `json:"destination_target_id"`
	DestinationSelectedReference string               `json:"destination_selected_reference"`
	TargetStatus                 *domain.PelletStatus `json:"target_status,omitempty"`
	Missing                      bool                 `json:"missing"`
	Reason                       string               `json:"reason"`

	// Rewritten snapshot fields (used by apply and token hashing).
	RewrittenTitle       string  `json:"-"`
	RewrittenDescription string  `json:"-"`
	ExternalID           *string `json:"-"`
	GroupName            *string `json:"-"`
}

// ImportCheckpointPlan summarizes one imported review checkpoint's remapped
// scope and recomputed readiness.
type ImportCheckpointPlan struct {
	SourceNumber      int64                        `json:"source_number"`
	SourceID          string                       `json:"source_id"`
	DestinationNumber int64                        `json:"destination_number"`
	DestinationID     string                       `json:"destination_id"`
	DestinationStatus domain.PelletStatus          `json:"destination_status"`
	Removed           bool                         `json:"removed,omitempty"`
	Ready             bool                         `json:"ready"`
	Targets           []ImportCheckpointTargetPlan `json:"targets"`
}

type ImportTextMatchAction string

const (
	ImportMatchReplace       ImportTextMatchAction = "replace"
	ImportMatchSkipProtected ImportTextMatchAction = "skip_protected"
	ImportMatchSkipLiteral   ImportTextMatchAction = "skip_literal"
	ImportMatchKeepUnmapped  ImportTextMatchAction = "keep_unmapped"
)

// ImportTextMatch records one matched source pellet reference in imported text
// along with its deterministic preview ID, location, surrounding snippet,
// action taken, and omitted-reference collision analysis.
type ImportTextMatch struct {
	MatchID               string                      `json:"match_id"`
	OwnerType             string                      `json:"owner_type"`
	Owner                 string                      `json:"owner"`
	DestinationOwner      string                      `json:"destination_owner"`
	Field                 string                      `json:"field"`
	ByteOffset            int                         `json:"byte_offset"`
	ByteEnd               int                         `json:"byte_end"`
	Line                  int                         `json:"line"`
	Column                int                         `json:"column"`
	Token                 string                      `json:"token"`
	SourceReference       string                      `json:"source_reference"`
	Replacement           string                      `json:"replacement,omitempty"`
	Action                ImportTextMatchAction       `json:"action"`
	ProtectionReason      domain.TextProtectionReason `json:"protection_reason,omitempty"`
	MappedBy              string                      `json:"mapped_by,omitempty"`
	Omitted               bool                        `json:"omitted,omitempty"`
	ResolvesInDestDB      bool                        `json:"resolves_in_destination_db,omitempty"`
	DestDBMatch           string                      `json:"destination_db_match,omitempty"`
	DestDBProject         string                      `json:"destination_db_project,omitempty"`
	MatchesNewAllocation  bool                        `json:"matches_new_allocation,omitempty"`
	NewAllocationID       string                      `json:"new_allocation_id,omitempty"`
	NewAllocationSourceID string                      `json:"new_allocation_source_id,omitempty"`
	Acknowledged          bool                        `json:"acknowledged,omitempty"`
	Snippet               string                      `json:"snippet"`
}

// ImportTextDiff summarizes the unified line diff for one modified text field.
type ImportTextDiff struct {
	OwnerType        string `json:"owner_type"`
	Owner            string `json:"owner"`
	DestinationOwner string `json:"destination_owner"`
	Field            string `json:"field"`
	ReplacementCount int    `json:"replacement_count"`
	Diff             string `json:"diff"`
}

// ImportOmittedReference aggregates all occurrences of one source reference
// outside the export selection.
type ImportOmittedReference struct {
	SourceReference      string   `json:"source_reference"`
	Tokens               []string `json:"tokens"`
	MatchIDs             []string `json:"match_ids"`
	MappedTo             string   `json:"mapped_to,omitempty"`
	ReplacedCount        int      `json:"replaced_count"`
	UnchangedCount       int      `json:"unchanged_count"`
	ResolvesInDestDB     bool     `json:"resolves_in_destination_db"`
	DestDBMatches        []string `json:"destination_db_matches,omitempty"`
	MatchesNewAllocation bool     `json:"matches_new_allocation"`
	NewAllocationIDs     []string `json:"new_allocation_ids,omitempty"`
	Acknowledged         bool     `json:"acknowledged"`
	Blocking             bool     `json:"blocking"`
}

// ImportConflict describes one blocking condition that prevents applying the
// import plan (and withholds the plan token).
type ImportConflict struct {
	Kind            string `json:"kind"`
	Message         string `json:"message"`
	Group           string `json:"group,omitempty"`
	SourceReference string `json:"source_reference,omitempty"`
	MatchID         string `json:"match_id,omitempty"`
	Owner           string `json:"owner,omitempty"`
	Field           string `json:"field,omitempty"`
	Hint            string `json:"hint,omitempty"`
}

// ImportCounts aggregates record and text-substitution counts for an import.
type ImportCounts struct {
	Pellets               int                `json:"pellets"`
	Groups                int                `json:"groups"`
	GroupsCreated         int                `json:"groups_created"`
	GroupsReused          int                `json:"groups_reused"`
	GroupsConflicting     int                `json:"groups_conflicting"`
	Targets               int                `json:"targets"`
	BySourceStatus        ExportStatusCounts `json:"by_source_status"`
	ByDestinationStatus   ExportStatusCounts `json:"by_destination_status"`
	ByKind                ExportKindCounts   `json:"by_kind"`
	TextMatches           int                `json:"text_matches"`
	TextReplacements      int                `json:"text_replacements"`
	TextSkippedProtected  int                `json:"text_skipped_protected"`
	TextSkippedLiteral    int                `json:"text_skipped_literal"`
	TextUnmappedOmitted   int                `json:"text_unmapped_omitted"`
	TextModifiedFields    int                `json:"text_modified_fields"`
	OmittedReferenceCount int                `json:"omitted_reference_count"`
}

// ImportPlannedPellet carries the rewritten fields for one incoming pellet
// (not directly serialized into CLI JSON; consumed by token hashing and apply).
type ImportPlannedPellet struct {
	Source            TransferPellet
	DestinationNumber int64
	DestinationStatus domain.PelletStatus
	DestinationGroup  *int64 // file-local group key
	RewrittenTitle    string
	RewrittenDesc     string
}

// ImportPlan is the complete deterministic import preview produced from a
// validated TransferSnapshot and one consistent destination database snapshot.
type ImportPlan struct {
	Applicable             bool
	PlanToken              string
	FileDigest             string
	ExportUUID             string
	FormatVersion          int
	SourceProject          string
	SourceAliases          []string
	SelectionMode          TransferSelectionMode
	DestinationDatabaseID  string
	DestinationProject     string
	DestinationProjectID   int64
	DestinationAliases     []string
	NextPelletNumberBefore int64
	NextPelletNumberAfter  int64
	Options                ImportResolvedOptions
	Counts                 ImportCounts
	IDMap                  []ImportPelletMapping
	Reservations           []ImportReservation
	Groups                 []ImportGroupResolution
	Queue                  ImportQueuePlan
	LifecycleChanges       []ImportLifecycleChange
	ReviewCheckpoints      []ImportCheckpointPlan
	TextDiffs              []ImportTextDiff
	TextMatches            []ImportTextMatch
	OmittedReferences      []ImportOmittedReference
	Warnings               []string
	Conflicts              []ImportConflict

	// PlannedPellets holds the post-substitution pellet payloads in ascending
	// source_number order for token commitment and atomic apply.
	PlannedPellets []ImportPlannedPellet
}

// ImportReceipt records the authoritative committed result of an atomic
// `pl import FILE --apply TOKEN` execution or its idempotent replay.
type ImportReceipt struct {
	Version                int                      `json:"version"`
	Replayed               bool                     `json:"-"`
	ExportUUID             string                   `json:"export_uuid"`
	FileDigest             string                   `json:"file_digest"`
	PlanToken              string                   `json:"plan_token"`
	FormatVersion          int                      `json:"format_version"`
	ImportedAt             time.Time                `json:"imported_at"`
	SourceProject          string                   `json:"source_project"`
	SourceAliases          []string                 `json:"source_aliases"`
	SelectionMode          TransferSelectionMode    `json:"selection_mode"`
	DestinationDatabaseID  string                   `json:"destination_database_id"`
	DestinationProject     string                   `json:"destination_project"`
	DestinationProjectID   int64                    `json:"destination_project_id"`
	DestinationAliases     []string                 `json:"destination_aliases"`
	NextPelletNumberBefore int64                    `json:"next_pellet_number_before"`
	NextPelletNumberAfter  int64                    `json:"next_pellet_number_after"`
	Options                ImportResolvedOptions    `json:"options"`
	Counts                 ImportCounts             `json:"counts"`
	IDMap                  []ImportPelletMapping    `json:"id_map"`
	Reservations           []ImportReservation      `json:"reservations"`
	Groups                 []ImportGroupResolution  `json:"groups"`
	Queue                  ImportQueuePlan          `json:"queue"`
	LifecycleChanges       []ImportLifecycleChange  `json:"lifecycle_changes"`
	ReviewCheckpoints      []ImportCheckpointPlan   `json:"review_checkpoints"`
	TextDiffs              []ImportTextDiff         `json:"text_diffs"`
	OmittedReferences      []ImportOmittedReference `json:"omitted_references"`
	Warnings               []string                 `json:"warnings"`
}

// TransferImporter plans read-only imports against an initialized live Pellets
// SQLite database without mutating it.
type TransferImporter interface {
	PlanImport(ctx context.Context, project ExportProjectSelector, snapshot TransferSnapshot, options ImportOptions) (ImportPlan, error)
	Close() error
}

// TransferApplier atomically applies a previewed import plan under a SQLite
// write transaction and replays committed receipts safely.
type TransferApplier interface {
	ApplyImport(ctx context.Context, project ExportProjectSelector, snapshot TransferSnapshot, options ImportOptions, planToken string) (ImportReceipt, error)
	Close() error
}
