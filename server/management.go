package main

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
)

func (s *state) managementRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/groups", s.createGroup)
	mux.HandleFunc("PUT /api/v1/groups/{group}/members/{user}", s.changeMembership)
	mux.HandleFunc("DELETE /api/v1/groups/{group}/members/{user}", s.changeMembership)
	mux.HandleFunc("PUT /api/v1/grants/{resource}", s.changeGrant)
	mux.HandleFunc("PUT /api/v1/users/{user}/quota", s.changeQuota)
	mux.HandleFunc("GET /api/v1/grants/{resource}", s.readGrant)
	mux.HandleFunc("GET /api/v1/auth/devices", s.listDevices)
	mux.HandleFunc("DELETE /api/v1/auth/devices/{device}", s.revokeDevice)
	mux.HandleFunc("GET /api/v1/audit", s.readAudit)
}

func (s *state) createGroup(w http.ResponseWriter, r *http.Request) {
	var input struct{ Name string }
	if !readJSON(w, r, &input) {
		return
	}
	if !validUsername.MatchString(input.Name) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		var id int64
		if err := tx.QueryRowContext(ctx, "INSERT INTO groups(name) VALUES(?) ON CONFLICT(name) DO NOTHING RETURNING id", input.Name).Scan(&id); err != nil {
			if err == sql.ErrNoRows {
				return reply{http.StatusConflict, nil}, nil
			}
			return reply{}, err
		}
		return reply{http.StatusCreated, map[string]any{"id": id, "name": input.Name}}, audit(ctx, tx, user.ID, "group.created", id)
	}, true, true)
}

func pathID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id
}

func (s *state) changeMembership(w http.ResponseWriter, r *http.Request) {
	group, member := pathID(r, "group"), pathID(r, "user")
	if group <= 0 || member <= 0 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM groups WHERE id=?) AND EXISTS(SELECT 1 FROM users WHERE id=?)", group, member).Scan(&exists); err != nil {
			return reply{}, err
		}
		if !exists {
			return reply{http.StatusNotFound, nil}, nil
		}
		query, event := "INSERT OR IGNORE INTO group_members VALUES(?,?)", "group.member_added"
		if r.Method == http.MethodDelete {
			query, event = "DELETE FROM group_members WHERE group_id=? AND user_id=?", "group.member_removed"
		}
		if _, err := tx.ExecContext(ctx, query, group, member); err != nil {
			return reply{}, err
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, event, member)
	}, true, true)
}

func (s *state) changeGrant(w http.ResponseWriter, r *http.Request) {
	var input struct {
		UserID     int64 `json:"user_id"`
		GroupID    int64 `json:"group_id"`
		Permission *int
	}
	if !readJSON(w, r, &input) {
		return
	}
	resource := r.PathValue("resource")
	if !validUsername.MatchString(resource) || input.Permission == nil || *input.Permission < 0 || *input.Permission > 3 ||
		input.UserID < 0 || input.GroupID < 0 || (input.UserID == 0) == (input.GroupID == 0) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		table, column, principal, id := "user_grants", "user_id", "users", input.UserID
		if input.GroupID != 0 {
			table, column, principal, id = "group_grants", "group_id", "groups", input.GroupID
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+principal+" WHERE id=?)", id).Scan(&exists); err != nil {
			return reply{}, err
		}
		if !exists {
			return reply{http.StatusNotFound, nil}, nil
		}
		var err error
		if *input.Permission == 0 {
			_, err = tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE resource=? AND "+column+"=?", resource, id)
		} else {
			_, err = tx.ExecContext(ctx, "INSERT INTO "+table+" VALUES (?,?,?) ON CONFLICT DO UPDATE SET permission=excluded.permission", resource, id, *input.Permission)
		}
		if err != nil {
			return reply{}, err
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "grant.changed", id)
	}, true, true)
}

func effectivePermission(ctx context.Context, tx *sql.Tx, userID int64, resource string) (int, error) {
	var permission int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(permission),0) FROM (
		SELECT permission FROM user_grants WHERE user_id=? AND resource=?
		UNION ALL SELECT g.permission FROM group_grants g JOIN group_members m ON m.group_id=g.group_id
		WHERE m.user_id=? AND g.resource=?)`, userID, resource, userID, resource).Scan(&permission)
	return permission, err
}

func (s *state) readGrant(w http.ResponseWriter, r *http.Request) {
	resource := r.PathValue("resource")
	if !validUsername.MatchString(resource) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		permission, err := effectivePermission(ctx, tx, user.ID, resource)
		if err != nil {
			return reply{}, err
		}
		if permission == 0 {
			return reply{http.StatusForbidden, nil}, nil
		}
		return reply{http.StatusOK, map[string]int{"permission": permission}}, nil
	}, true, false)
}

func (s *state) changeQuota(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Bytes *int64 `json:"quota_bytes"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	id := pathID(r, "user")
	if id <= 0 || (input.Bytes != nil && *input.Bytes < 0) {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		result, err := tx.ExecContext(ctx, "UPDATE users SET quota_bytes=? WHERE id=?", input.Bytes, id)
		if err != nil {
			return reply{}, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return reply{}, err
		}
		if count == 0 {
			return reply{http.StatusNotFound, nil}, nil
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "quota.changed", id)
	}, true, true)
}

func (s *state) listDevices(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		type device struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Expires int64  `json:"expires"`
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,device,expires FROM sessions WHERE user_id=? AND expires>unixepoch() ORDER BY id", user.ID)
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		devices := make([]device, 0)
		for rows.Next() {
			var item device
			if err := rows.Scan(&item.ID, &item.Name, &item.Expires); err != nil {
				return reply{}, err
			}
			devices = append(devices, item)
		}
		return reply{http.StatusOK, devices}, rows.Err()
	}, true, false)
}

func (s *state) revokeDevice(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, r *http.Request) (reply, error) {
		result, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE id=? AND user_id=?", r.PathValue("device"), user.ID)
		if err != nil {
			return reply{}, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return reply{}, err
		}
		if count == 0 {
			return reply{http.StatusNotFound, nil}, nil
		}
		return reply{http.StatusNoContent, nil}, audit(ctx, tx, user.ID, "session.revoked", user.ID)
	}, true, false)
}

func (s *state) readAudit(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, _ account, _ *http.Request) (reply, error) {
		type event struct {
			Actor    *int64 `json:"actor"`
			Event    string `json:"event"`
			Subject  *int64 `json:"subject"`
			Occurred int64  `json:"occurred"`
		}
		rows, err := tx.QueryContext(ctx, "SELECT actor,event,subject,occurred FROM audit_log ORDER BY id DESC LIMIT 100")
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		events := make([]event, 0)
		for rows.Next() {
			var item event
			if err := rows.Scan(&item.Actor, &item.Event, &item.Subject, &item.Occurred); err != nil {
				return reply{}, err
			}
			events = append(events, item)
		}
		return reply{http.StatusOK, events}, rows.Err()
	}, true, true)
}
