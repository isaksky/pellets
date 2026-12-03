package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

// GroupRepository shares the group operations used by command and web services.
type GroupRepository struct{ db *sql.DB }

func OpenGroupRepository(ctx context.Context, path string) (*GroupRepository, error) {
	db, err := Open(ctx, path)
	if err != nil {
		return nil, err
	}
	return &GroupRepository{db: db}, nil
}
func (r *GroupRepository) Close() error { return r.db.Close() }

const groupSelect = `SELECT group_id,project_id,name,context,revision,
 strftime('%Y-%m-%dT%H:%M:%fZ',created_at),strftime('%Y-%m-%dT%H:%M:%fZ',updated_at) FROM groups`

func scanGroup(row pelletScanner) (storage.Group, error) {
	var g storage.Group
	var created, updated string
	if err := row.Scan(&g.ID, &g.ProjectID, &g.Name, &g.Context, &g.Revision, &created, &updated); err != nil {
		return g, err
	}
	var err error
	if g.CreatedAt, err = parseProjectTimestamp("group created_at", created); err != nil {
		return g, err
	}
	g.UpdatedAt, err = parseProjectTimestamp("group updated_at", updated)
	return g, err
}
func readGroup(ctx context.Context, q projectQuery, project storage.Project, id int64) (storage.Group, error) {
	if err := ensureStoredProject(ctx, q, project); err != nil {
		return storage.Group{}, err
	}
	g, err := scanGroup(q.QueryRowContext(ctx, groupSelect+" WHERE project_id=? AND group_id=?", project.ID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return g, domain.NewError(domain.NotFound, "group_not_found", "group does not exist in this project", map[string]any{"group_id": id})
	}
	return g, groupStorageError(err)
}
func (r *GroupRepository) ReadGroup(ctx context.Context, project storage.Project, id int64) (storage.Group, error) {
	return readGroup(ctx, r.db, project, id)
}
func (r *GroupRepository) ListGroups(ctx context.Context, project storage.Project) ([]storage.Group, error) {
	if err := ensureStoredProject(ctx, r.db, project); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, groupSelect+" WHERE project_id=? ORDER BY name COLLATE BINARY,group_id", project.ID)
	if err != nil {
		return nil, groupStorageError(err)
	}
	defer rows.Close()
	result := []storage.Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, groupStorageError(err)
		}
		result = append(result, g)
	}
	return result, groupStorageError(rows.Err())
}
func (r *GroupRepository) write(ctx context.Context, f func(*sql.Conn) (storage.Group, error)) (storage.Group, error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return storage.Group{}, groupStorageError(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return storage.Group{}, groupStorageError(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	result, err := f(conn)
	if err != nil {
		return storage.Group{}, groupStorageError(err)
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return result, groupStorageError(err)
}
func (r *GroupRepository) CreateGroup(ctx context.Context, project storage.Project, name string) (storage.Group, error) {
	if err := storage.ValidateGroupName(name); err != nil {
		return storage.Group{}, err
	}
	return r.write(ctx, func(conn *sql.Conn) (storage.Group, error) {
		if err := ensureStoredProject(ctx, conn, project); err != nil {
			return storage.Group{}, err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO groups(project_id,name,created_at,updated_at) VALUES(?,?,julianday('now'),julianday('now')) ON CONFLICT(project_id,name) DO NOTHING`, project.ID, name)
		if err != nil {
			return storage.Group{}, err
		}
		return scanGroup(conn.QueryRowContext(ctx, groupSelect+" WHERE project_id=? AND name=?", project.ID, name))
	})
}
func (r *GroupRepository) EditGroupContext(ctx context.Context, project storage.Project, id, revision int64, markdown string) (storage.Group, error) {
	if err := storage.ValidateGroupContext(markdown); err != nil {
		return storage.Group{}, err
	}
	return r.update(ctx, project, id, revision, func(conn *sql.Conn, g storage.Group) error {
		_, err := conn.ExecContext(ctx, `UPDATE groups SET context=?,revision=revision+1,updated_at=MAX(updated_at,julianday('now')) WHERE group_id=?`, markdown, g.ID)
		return err
	})
}

func (r *GroupRepository) CreateGroupWithContext(ctx context.Context, project storage.Project, name, markdown string) (storage.Group, error) {
	if err := storage.ValidateGroupName(name); err != nil {
		return storage.Group{}, err
	}
	if err := storage.ValidateGroupContext(markdown); err != nil {
		return storage.Group{}, err
	}
	return r.write(ctx, func(conn *sql.Conn) (storage.Group, error) {
		if err := ensureStoredProject(ctx, conn, project); err != nil {
			return storage.Group{}, err
		}
		result, err := conn.ExecContext(ctx, `INSERT INTO groups(project_id,name,context,created_at,updated_at) VALUES(?,?,?,julianday('now'),julianday('now')) ON CONFLICT(project_id,name) DO NOTHING`, project.ID, name, markdown)
		if err != nil {
			return storage.Group{}, err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return storage.Group{}, err
		}
		if inserted == 0 {
			return storage.Group{}, domain.NewError(domain.Conflict, "group_name_conflict", "a group with that exact name already exists in this project", map[string]any{"name": name})
		}
		return scanGroup(conn.QueryRowContext(ctx, groupSelect+" WHERE project_id=? AND name=?", project.ID, name))
	})
}
func (r *GroupRepository) RenameGroup(ctx context.Context, project storage.Project, id, revision int64, name string) (storage.Group, error) {
	if err := storage.ValidateGroupName(name); err != nil {
		return storage.Group{}, err
	}
	return r.update(ctx, project, id, revision, func(conn *sql.Conn, g storage.Group) error {
		if g.Name == name {
			return nil
		}
		var collision bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM groups WHERE project_id=? AND name=?)", project.ID, name).Scan(&collision); err != nil {
			return err
		}
		if collision {
			return domain.NewError(domain.Conflict, "group_name_conflict", "a group with that exact name already exists in this project", map[string]any{"name": name})
		}
		_, err := conn.ExecContext(ctx, `UPDATE groups SET name=?,revision=revision+1,updated_at=MAX(updated_at,julianday('now')) WHERE group_id=?`, name, id)
		return err
	})
}
func (r *GroupRepository) update(ctx context.Context, project storage.Project, id, revision int64, f func(*sql.Conn, storage.Group) error) (storage.Group, error) {
	return r.write(ctx, func(conn *sql.Conn) (storage.Group, error) {
		g, err := readGroup(ctx, conn, project, id)
		if err != nil {
			return g, err
		}
		if revision < 1 || g.Revision != revision {
			return g, domain.NewError(domain.Conflict, "group_revision_conflict", "group changed; reload it before saving", map[string]any{"group_id": id, "revision": g.Revision})
		}
		if err := f(conn, g); err != nil {
			return storage.Group{}, err
		}
		return readGroup(ctx, conn, project, id)
	})
}

// transact runs f in an immediate transaction, committing only when commit is
// true. Dry runs take the same lock and checks, then roll back.
func (r *GroupRepository) transact(ctx context.Context, commit bool, f func(*sql.Conn) error) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return groupStorageError(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return groupStorageError(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	if err = f(conn); err != nil || !commit {
		return groupStorageError(err)
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return groupStorageError(err)
}

// DeleteGroup removes one group at the observed revision. Any member pellet,
// including a closed one awaiting purge, keeps the group; nothing is ungrouped.
func (r *GroupRepository) DeleteGroup(ctx context.Context, project storage.Project, id, revision int64, options storage.GroupDeleteOptions) (storage.Group, error) {
	var deleted storage.Group
	err := r.transact(ctx, !options.DryRun, func(conn *sql.Conn) error {
		g, err := readGroup(ctx, conn, project, id)
		if err != nil {
			return err
		}
		if revision < 1 || g.Revision != revision {
			return domain.NewError(domain.Conflict, "group_revision_conflict", "group changed; reload it before deleting", map[string]any{"group_id": id, "revision": g.Revision})
		}
		members, total, err := groupMemberCounts(ctx, conn, g.ID)
		if err != nil {
			return err
		}
		if total > 0 {
			return domain.NewError(domain.Conflict, "group_not_empty",
				"group still has member pellets; move or ungroup open pellets and purge closed ones before deleting it",
				map[string]any{"group_id": g.ID, "name": g.Name, "member_count": total, "members": members})
		}
		if !options.DryRun {
			if err := deleteGroupRow(ctx, conn, g.ID); err != nil {
				return err
			}
		}
		deleted = g
		return nil
	})
	if err != nil {
		return storage.Group{}, err
	}
	return deleted, nil
}

// PruneGroups removes every group without member pellets of any status. With
// Expected, the current selection must match the previewed IDs and revisions.
func (r *GroupRepository) PruneGroups(ctx context.Context, project storage.Project, options storage.GroupPruneOptions) ([]storage.Group, error) {
	var selected []storage.Group
	err := r.transact(ctx, !options.DryRun, func(conn *sql.Conn) error {
		if err := ensureStoredProject(ctx, conn, project); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, groupSelect+` WHERE project_id=?
 AND NOT EXISTS(SELECT 1 FROM pellets p WHERE p.group_record_id=groups.group_id)
 ORDER BY name COLLATE BINARY,group_id`, project.ID)
		if err != nil {
			return err
		}
		selected = []storage.Group{}
		for rows.Next() {
			g, err := scanGroup(rows)
			if err != nil {
				rows.Close()
				return err
			}
			selected = append(selected, g)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if options.Expected != nil {
			if len(selected) != len(options.Expected) {
				return confirmationChanged()
			}
			for i, g := range selected {
				if g.ID != options.Expected[i].ID || g.Revision != options.Expected[i].Revision {
					return confirmationChanged()
				}
			}
		}
		if options.DryRun {
			return nil
		}
		for _, g := range selected {
			if err := deleteGroupRow(ctx, conn, g.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return selected, nil
}

func groupMemberCounts(ctx context.Context, conn *sql.Conn, id int64) (map[string]int64, int64, error) {
	rows, err := conn.QueryContext(ctx, "SELECT status,COUNT(*) FROM pellets WHERE group_record_id=? GROUP BY status ORDER BY status", id)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	counts, total := map[string]int64{}, int64(0)
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, 0, err
		}
		counts[status] = n
		total += n
	}
	return counts, total, rows.Err()
}

func deleteGroupRow(ctx context.Context, conn *sql.Conn, id int64) error {
	result, err := conn.ExecContext(ctx, "DELETE FROM groups WHERE group_id=?", id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = fmt.Errorf("deleted %d group rows for group %d, want 1", n, id)
	}
	return err
}

func groupStorageError(err error) error {
	if err == nil {
		return nil
	}
	var known *domain.Error
	if errors.As(err, &known) {
		return err
	}
	if stable := stableDatabaseError("access project groups", err); stable != nil {
		return stable
	}
	return domain.WrapError(domain.Storage, "group_storage_failed", "could not access project groups", nil, err)
}

func (r *WebReader) ListGroups(ctx context.Context, p storage.Project) ([]storage.Group, error) {
	return (&GroupRepository{db: r.db}).ListGroups(ctx, p)
}
func (r *WebReader) ReadGroup(ctx context.Context, p storage.Project, id int64) (storage.Group, error) {
	return (&GroupRepository{db: r.db}).ReadGroup(ctx, p, id)
}
func (w *WebWriter) CreateGroup(ctx context.Context, p storage.Project, name string) (storage.Group, error) {
	return (&GroupRepository{db: w.db}).CreateGroup(ctx, p, name)
}
func (w *WebWriter) EditGroupContext(ctx context.Context, p storage.Project, id, revision int64, markdown string) (storage.Group, error) {
	return (&GroupRepository{db: w.db}).EditGroupContext(ctx, p, id, revision, markdown)
}
func (w *WebWriter) RenameGroup(ctx context.Context, p storage.Project, id, revision int64, name string) (storage.Group, error) {
	return (&GroupRepository{db: w.db}).RenameGroup(ctx, p, id, revision, name)
}

func (w *WebWriter) CreateGroupWithContext(ctx context.Context, p storage.Project, name, markdown string) (storage.Group, error) {
	return (&GroupRepository{db: w.db}).CreateGroupWithContext(ctx, p, name, markdown)
}
