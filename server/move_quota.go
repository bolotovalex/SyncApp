package main

import (
	"context"
	"database/sql"
	"net/http"
)

func migrateMoveQuotas(ctx context.Context, tx *sql.Tx) error {
	for _, query := range []string{
		`CREATE TABLE move_quota_reservations (
			revision TEXT PRIMARY KEY, owner INTEGER NOT NULL REFERENCES users(id), size INTEGER NOT NULL CHECK(size>0)
		)`,
		"CREATE INDEX move_quota_reservations_by_owner ON move_quota_reservations(owner)",
		"PRAGMA user_version=17",
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return nil
}

type moveQuotaReservation struct {
	owner, size int64
}

func checkMoveQuota(ctx context.Context, tx *sql.Tx, source, destination indexedPath, revision string, tree bool) (moveQuotaReservation, int, error) {
	owner, personal := personalOwner(destination.resource)
	if !personal {
		return moveQuotaReservation{}, http.StatusOK, nil
	}
	reservation := moveQuotaReservation{owner: owner}
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(r.size),0) FROM indexed_files i
		JOIN file_revisions r ON r.revision=i.revision
		LEFT JOIN file_owners o ON o.resource=i.resource AND o.path=i.path
		WHERE i.resource=? AND (i.path=? OR (? AND substr(i.path,1,length(?)+1)=?||'/'))
		AND (o.owner IS NULL OR o.owner<>?)`, source.resource, source.relative, tree, source.relative, source.relative, owner).
		Scan(&reservation.size)
	if err != nil {
		return reservation, 0, err
	}
	if reservation.size == 0 {
		return reservation, http.StatusOK, nil
	}
	var quota *int64
	if err := tx.QueryRowContext(ctx, "SELECT quota_bytes FROM users WHERE id=?", owner).Scan(&quota); err != nil {
		return reservation, 0, err
	}
	if quota == nil {
		return reservation, http.StatusOK, nil
	}
	usage, err := quotaUsage(ctx, tx, owner, revision)
	if err != nil {
		return reservation, 0, err
	}
	if usage > *quota || reservation.size > *quota-usage {
		return reservation, http.StatusInsufficientStorage, nil
	}
	return reservation, http.StatusOK, nil
}

func saveMoveQuota(ctx context.Context, tx *sql.Tx, revision string, reservation moveQuotaReservation) error {
	if reservation.size == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO move_quota_reservations VALUES(?,?,?)", revision, reservation.owner, reservation.size)
	return err
}

func releaseMoveQuota(ctx context.Context, tx *sql.Tx, revision string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM move_quota_reservations WHERE revision=?", revision)
	return err
}
