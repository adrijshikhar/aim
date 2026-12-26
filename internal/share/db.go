package share

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
	"modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"
)

type ShareDB struct {
	db     *sql.DB
	dbPath string
	mu     sync.RWMutex
}

// NewShareDB initializes and runs migrations for the SQLite database at <aimDir>/share.db.
func NewShareDB(aimDir string) (*ShareDB, error) {
	if err := os.MkdirAll(aimDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create share directory: %w", err)
	}

	dbPath := filepath.Join(aimDir, "share.db")
	// One process at a time sets the database up. Two at once can lock each other out, or both repair a damaged file.
	lock, err := merge.LockExclusive(dbPath+".lock", storeLockTimeout)
	if err != nil {
		return nil, fmt.Errorf("lock the share database: %w", err)
	}
	defer func() { _ = lock.Unlock() }()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	// Optimize SQLite for concurrent access
	db.SetMaxOpenConns(1) // Single open connection prevents SQLITE_BUSY in multi-goroutine CLI/web

	sdb := &ShareDB{
		db:     db,
		dbPath: dbPath,
	}

	if err := sdb.initSchema(); err != nil {
		_ = db.Close()
		if !isDamaged(err) {
			return nil, fmt.Errorf("failed to initialize schema: %w", err)
		}
		// Auto-recovery: if database file is corrupt, quarantine it and initialize a clean database
		backupPath := fmt.Sprintf("%s.corrupt.%d", dbPath, time.Now().UnixNano())
		_ = os.Rename(dbPath, backupPath)
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")

		freshDB, freshErr := sql.Open("sqlite", dbPath)
		if freshErr == nil {
			freshDB.SetMaxOpenConns(1)
			sdb.db = freshDB
			if freshSchemaErr := sdb.initSchema(); freshSchemaErr == nil {
				_ = os.Chmod(dbPath, 0600)
				if migErr := sdb.migrateLegacyAuditLogs(aimDir); migErr != nil {
					logger.Debug("[share] Failed to migrate legacy audit logs: %v", migErr)
				}
				return sdb, nil
			}
			_ = freshDB.Close()
		}
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	_ = os.Chmod(dbPath, 0600)

	// Migrate existing JSON audit logs if table is empty
	if migErr := sdb.migrateLegacyAuditLogs(aimDir); migErr != nil {
		logger.Debug("[share] Failed to migrate legacy audit logs: %v", migErr)
	}

	return sdb, nil
}

// isDamaged reports whether SQLite found the file itself to be broken. A database that another process has locked is
// not: moved aside, it would take the requests and the audit log with it while that process uses it.
func isDamaged(err error) bool {
	var failure *sqlite.Error
	if !errors.As(err, &failure) {
		return false
	}
	code := failure.Code() & 0xff // without the extended part
	return code == sqlitelib.SQLITE_CORRUPT || code == sqlitelib.SQLITE_NOTADB
}

func (s *ShareDB) initSchema() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pragmas := []string{
		"PRAGMA busy_timeout=5000;", // first: switching to WAL needs the lock that another process can hold
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return err
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS share_requests (
		id TEXT PRIMARY KEY,
		direction TEXT NOT NULL,
		peer_id TEXT NOT NULL,
		peer_ip TEXT NOT NULL,
		profile_name TEXT NOT NULL,
		agent TEXT NOT NULL,
		requested_hours INTEGER NOT NULL,
		status TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		expires_at DATETIME NOT NULL,
		lease_id TEXT,
		error_message TEXT,
		lender_key BLOB
	);

	CREATE INDEX IF NOT EXISTS idx_requests_dir_status ON share_requests(direction, status);
	CREATE INDEX IF NOT EXISTS idx_requests_expires ON share_requests(expires_at);

	CREATE TABLE IF NOT EXISTS share_audit_logs (
		id TEXT PRIMARY KEY,
		timestamp DATETIME NOT NULL,
		action TEXT NOT NULL,
		actor TEXT NOT NULL,
		profile TEXT,
		agent TEXT,
		details TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON share_audit_logs(timestamp DESC);
	`

	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return err
	}
	// Databases of 0.22.3 and older have no lender_key.
	var hasKey bool
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) > 0 FROM pragma_table_info('share_requests') WHERE name = 'lender_key'").Scan(&hasKey); err != nil {
		return err
	}
	if hasKey {
		return nil
	}
	_, err := s.db.ExecContext(ctx, "ALTER TABLE share_requests ADD COLUMN lender_key BLOB")
	return err
}

// dbTimeFormat stores timestamps in fixed-width UTC RFC3339 format with 9 zero-padded nanosecond digits.
// Unlike time.RFC3339Nano which trims trailing zeros and disrupts SQLite lexicographical sorting,
// dbTimeFormat preserves exact fixed width (30 chars) so ORDER BY string comparisons strictly match chronological order.
const dbTimeFormat = "2006-01-02T15:04:05.000000000Z07:00"

func formatDBTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(dbTimeFormat)
}

func parseDBTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t
	}
	return time.Time{}
}

func (s *ShareDB) migrateLegacyAuditLogs(aimDir string) error {
	legacyFile := filepath.Join(aimDir, "share_audit.json")
	data, err := os.ReadFile(legacyFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read legacy audit file: %w", err)
	}
	if len(data) == 0 {
		return nil
	}

	var legacyLogs []AuditEntry
	if err := json.Unmarshal(data, &legacyLogs); err != nil {
		return fmt.Errorf("unmarshal legacy audit logs: %w", err)
	}
	if len(legacyLogs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM share_audit_logs").Scan(&count); err != nil {
		return fmt.Errorf("count existing audit logs: %w", err)
	}
	if count > 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin legacy audit migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO share_audit_logs (id, timestamp, action, actor, profile, agent, details)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("prepare legacy audit insert: %w", err)
	}
	defer stmt.Close()

	for _, entry := range legacyLogs {
		if entry.ID == "" {
			entry.ID = GenerateID("aud")
		}
		if _, err := stmt.ExecContext(ctx, entry.ID, formatDBTime(entry.Timestamp), entry.Action, entry.Actor, entry.Profile, entry.Agent, entry.Details); err != nil {
			return fmt.Errorf("insert legacy audit log %s: %w", entry.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit legacy audit migration: %w", err)
	}
	return nil
}

// Close closes the database connection.
func (s *ShareDB) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// SaveRequest upserts a lease request (incoming or outgoing).
func (s *ShareDB) SaveRequest(ctx context.Context, req ShareRequestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if req.ID == "" {
		return errors.New("request id cannot be empty")
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = time.Now()
	}
	if req.ExpiresAt.IsZero() {
		req.ExpiresAt = req.CreatedAt.Add(RequestLifetime)
	}
	if req.Status == "" {
		req.Status = "pending"
	}

	query := `
	INSERT INTO share_requests (
		id, direction, peer_id, peer_ip, profile_name, agent,
		requested_hours, status, created_at, expires_at, lease_id, error_message, lender_key
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		direction = excluded.direction,
		peer_id = excluded.peer_id,
		peer_ip = excluded.peer_ip,
		profile_name = excluded.profile_name,
		agent = excluded.agent,
		requested_hours = excluded.requested_hours,
		status = excluded.status,
		expires_at = excluded.expires_at,
		lease_id = excluded.lease_id,
		error_message = excluded.error_message,
		lender_key = excluded.lender_key
	`

	_, err := s.db.ExecContext(ctx, query,
		req.ID, req.Direction, req.PeerID, req.PeerIP, req.ProfileName, req.Agent,
		req.RequestedHours, req.Status,
		formatDBTime(req.CreatedAt),
		formatDBTime(req.ExpiresAt),
		req.LeaseID, req.ErrorMessage, []byte(req.LenderKey),
	)
	return err
}

// GetRequest retrieves a single request record by ID.
func (s *ShareDB) GetRequest(ctx context.Context, id string) (*ShareRequestRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, direction, peer_id, peer_ip, profile_name, agent,
	       requested_hours, status, created_at, expires_at, lease_id, error_message, lender_key
	FROM share_requests
	WHERE id = ?
	`
	row := s.db.QueryRowContext(ctx, query, id)

	var (
		r        ShareRequestRecord
		created  string
		expires  string
		leaseID  sql.NullString
		errorMsg sql.NullString
	)

	err := row.Scan(
		&r.ID, &r.Direction, &r.PeerID, &r.PeerIP, &r.ProfileName, &r.Agent,
		&r.RequestedHours, &r.Status, &created, &expires, &leaseID, &errorMsg, (*[]byte)(&r.LenderKey),
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	r.CreatedAt = parseDBTime(created)
	r.ExpiresAt = parseDBTime(expires)

	if leaseID.Valid {
		r.LeaseID = leaseID.String
	}
	if errorMsg.Valid {
		r.ErrorMessage = errorMsg.String
	}

	return &r, nil
}

// GetPendingIncomingRequests returns all active incoming requests awaiting manual host approval.
func (s *ShareDB) GetPendingIncomingRequests(ctx context.Context) ([]ShareRequestRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, direction, peer_id, peer_ip, profile_name, agent,
	       requested_hours, status, created_at, expires_at, lease_id, error_message
	FROM share_requests
	WHERE direction = 'incoming' AND status = 'pending'
	ORDER BY created_at DESC, rowid DESC
	`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]ShareRequestRecord, 0)
	now := time.Now()

	for rows.Next() {
		var (
			r        ShareRequestRecord
			created  string
			expires  string
			leaseID  sql.NullString
			errorMsg sql.NullString
		)
		if err := rows.Scan(
			&r.ID, &r.Direction, &r.PeerID, &r.PeerIP, &r.ProfileName, &r.Agent,
			&r.RequestedHours, &r.Status, &created, &expires, &leaseID, &errorMsg,
		); err != nil {
			continue
		}

		r.CreatedAt = parseDBTime(created)
		r.ExpiresAt = parseDBTime(expires)

		if leaseID.Valid {
			r.LeaseID = leaseID.String
		}
		if errorMsg.Valid {
			r.ErrorMessage = errorMsg.String
		}

		if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
			continue // skip expired requests in pending view
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

// GetPendingOutgoingRequests returns all active outgoing requests sent to peers.
func (s *ShareDB) GetPendingOutgoingRequests(ctx context.Context) ([]ShareRequestRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, direction, peer_id, peer_ip, profile_name, agent,
	       requested_hours, status, created_at, expires_at, lease_id, error_message
	FROM share_requests
	WHERE direction = 'outgoing' AND status = 'pending'
	ORDER BY created_at DESC, rowid DESC
	`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]ShareRequestRecord, 0)
	now := time.Now()

	for rows.Next() {
		var (
			r        ShareRequestRecord
			created  string
			expires  string
			leaseID  sql.NullString
			errorMsg sql.NullString
		)
		if err := rows.Scan(
			&r.ID, &r.Direction, &r.PeerID, &r.PeerIP, &r.ProfileName, &r.Agent,
			&r.RequestedHours, &r.Status, &created, &expires, &leaseID, &errorMsg,
		); err != nil {
			continue
		}

		r.CreatedAt = parseDBTime(created)
		r.ExpiresAt = parseDBTime(expires)

		if leaseID.Valid {
			r.LeaseID = leaseID.String
		}
		if errorMsg.Valid {
			r.ErrorMessage = errorMsg.String
		}

		if !r.ExpiresAt.IsZero() && now.After(r.ExpiresAt) {
			continue
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

// UpdateRequestStatus updates status, lease ID, and error message for a request.
func (s *ShareDB) UpdateRequestStatus(ctx context.Context, id string, status string, leaseID string, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `
	UPDATE share_requests
	SET status = ?, lease_id = ?, error_message = ?
	WHERE id = ?
	`
	_, err := s.db.ExecContext(ctx, query, status, leaseID, errMsg, id)
	return err
}

// TransitionRequestStatus atomically updates a request status from fromStatus to toStatus.
// Returns (true, nil) if successfully transitioned, or (false, nil) if the request was not in fromStatus.
func (s *ShareDB) TransitionRequestStatus(ctx context.Context, id, fromStatus, toStatus, leaseID, errMsg string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `
	UPDATE share_requests
	SET status = ?, lease_id = ?, error_message = ?
	WHERE id = ? AND status = ?
	`
	res, err := s.db.ExecContext(ctx, query, toStatus, leaseID, errMsg, id, fromStatus)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// CancelRequest marks a request as cancelled only if it is currently pending.
// Returns (true, nil) if successfully cancelled, or (false, nil) if the request was not pending or not found.
func (s *ShareDB) CancelRequest(ctx context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `
	UPDATE share_requests
	SET status = 'cancelled'
	WHERE id = ? AND status = 'pending'
	`
	res, err := s.db.ExecContext(ctx, query, id)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// AppendAudit records an audit entry into SQLite.
func (s *ShareDB) AppendAudit(ctx context.Context, entry AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry.ID == "" {
		entry.ID = GenerateID("aud")
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}

	query := `
	INSERT INTO share_audit_logs (id, timestamp, action, actor, profile, agent, details)
	VALUES (?, ?, ?, ?, ?, ?, ?)
	`
	_, err := s.db.ExecContext(ctx, query,
		entry.ID,
		formatDBTime(entry.Timestamp),
		entry.Action,
		entry.Actor,
		entry.Profile,
		entry.Agent,
		entry.Details,
	)
	return err
}

// GetAuditLogs returns the most recent audit log entries, up to limit.
func (s *ShareDB) GetAuditLogs(ctx context.Context, limit int) ([]AuditEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = 100
	}

	query := `
	SELECT id, timestamp, action, actor, profile, agent, details
	FROM share_audit_logs
	ORDER BY timestamp DESC, rowid DESC
	LIMIT ?
	`
	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	logs := make([]AuditEntry, 0)
	for rows.Next() {
		var (
			e       AuditEntry
			ts      string
			profile sql.NullString
			agent   sql.NullString
		)
		if err := rows.Scan(&e.ID, &ts, &e.Action, &e.Actor, &profile, &agent, &e.Details); err != nil {
			continue
		}
		e.Timestamp = parseDBTime(ts)
		if profile.Valid {
			e.Profile = profile.String
		}
		if agent.Valid {
			e.Agent = agent.String
		}
		logs = append(logs, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return logs, nil
}

// GetAuditCount returns the total number of recorded audit log entries.
func (s *ShareDB) GetAuditCount(ctx context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM share_audit_logs").Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}
