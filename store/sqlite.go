package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	_ "modernc.org/sqlite" // The pure-Go SQLite driver, registered as "sqlite".
)

// SQLite keeps a store in a SQLite database in WAL mode: the state's
// entries in one table, and history in tables of its own, indexed by room,
// by message, and by remote ID. Writes go through one connection; reads,
// which do not block the writer, through a pool of their own.
type SQLite struct {
	path     string
	db, read *sql.DB
	// reader is what reads prepare their statements on: the read pool,
	// or a snapshot's one connection, conn, which holds its transaction.
	reader interface {
		PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	}
	conn *sql.Conn
	// snapshot is set on a reader of OpenSQLiteReader's, which reads in
	// one transaction and does not write.
	snapshot bool
	// lock is the lock file OpenSQLite holds, released on Close.
	lock *os.File
	// The statements of Apply, prepared once on the writer's connection.
	putEntry, delEntry                            *sql.Stmt
	putRecord, putRecordRoom, delRecord           *sql.Stmt
	recordRooms, delRecordRooms                   *sql.Stmt
	putMessage, delMessage, delRemotes, putRemote *sql.Stmt
	// queries are the read pool's statements, prepared as first used,
	// by their SQL.
	queries sync.Map
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS entries (
	kind  TEXT NOT NULL,
	id    TEXT NOT NULL,
	value BLOB NOT NULL,
	PRIMARY KEY (kind, id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS records (
	log_id      INTEGER PRIMARY KEY,
	kind        INTEGER NOT NULL,
	room_ids    TEXT NOT NULL,
	message_id  TEXT NOT NULL DEFAULT '',
	prev_log_id INTEGER NOT NULL DEFAULT 0,
	link        TEXT NOT NULL DEFAULT '',
	link_room   TEXT NOT NULL DEFAULT '',
	raw         BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS records_message_id ON records (message_id, log_id) WHERE message_id != '';

CREATE TABLE IF NOT EXISTS record_rooms (
	room_id TEXT NOT NULL,
	log_id  INTEGER NOT NULL,
	kind    INTEGER NOT NULL,
	PRIMARY KEY (room_id, log_id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS messages (
	message_id TEXT PRIMARY KEY,
	room_id    TEXT NOT NULL,
	log_id     INTEGER NOT NULL,
	value      BLOB NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS message_remotes (
	server            TEXT NOT NULL,
	room_id           TEXT NOT NULL,
	remote_message_id TEXT NOT NULL,
	message_id        TEXT NOT NULL,
	PRIMARY KEY (server, room_id, remote_message_id, message_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS message_remotes_message_id ON message_remotes (message_id);
`

// readConnections bounds the read pool's connections.
const readConnections = 4

// OpenSQLite opens or creates the database at path, to write: it holds an
// exclusive lock on a file beside it, its path and .lock, until Close,
// failing with ErrLocked while another process holds it. The operating
// system releases the lock when the process ends, so a crash leaves none
// behind. On a system without file locks it takes none.
func OpenSQLite(path string) (*SQLite, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock); err != nil {
		lock.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s, err := openSQLite(path)
	if err != nil {
		lock.Close()
		return nil, err
	}
	s.lock = lock
	return s, nil
}

// sqliteDSN is the data source name of the database at path.
func sqliteDSN(path string) string {
	return "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
}

// openSQLite opens or creates the database at path, without its lock.
func openSQLite(path string) (*SQLite, error) {
	dsn := sqliteDSN(path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serializes writes, which SQLite requires anyway.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(sqliteSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating the schema in %s: %w", path, err)
	}
	// The database holds passkey credentials and session hashes. SQLite
	// gives its WAL and shared-memory files the database file's mode.
	if err := os.Chmod(path, 0o600); err != nil {
		db.Close()
		return nil, err
	}
	read, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		db.Close()
		return nil, err
	}
	read.SetMaxOpenConns(readConnections)
	read.SetMaxIdleConns(readConnections)
	s := &SQLite{path: path, db: db, read: read, reader: read}
	prepare := func(stmt **sql.Stmt, query string) {
		if err == nil {
			*stmt, err = db.Prepare(query)
		}
	}
	prepare(&s.putEntry, `INSERT INTO entries (kind, id, value) VALUES (?, ?, ?)
		ON CONFLICT (kind, id) DO UPDATE SET value = excluded.value`)
	prepare(&s.delEntry, `DELETE FROM entries WHERE kind = ? AND id = ?`)
	prepare(&s.putRecord, `INSERT INTO records (log_id, kind, room_ids, message_id, prev_log_id, link, link_room, raw) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (log_id) DO UPDATE SET kind = excluded.kind, room_ids = excluded.room_ids, message_id = excluded.message_id,
		prev_log_id = excluded.prev_log_id, link = excluded.link, link_room = excluded.link_room, raw = excluded.raw`)
	prepare(&s.putRecordRoom, `INSERT INTO record_rooms (room_id, log_id, kind) VALUES (?, ?, ?)
		ON CONFLICT (room_id, log_id) DO UPDATE SET kind = excluded.kind`)
	prepare(&s.recordRooms, `SELECT room_ids FROM records WHERE log_id = ?`)
	prepare(&s.delRecord, `DELETE FROM records WHERE log_id = ?`)
	prepare(&s.delRecordRooms, `DELETE FROM record_rooms WHERE room_id = ? AND log_id = ?`)
	prepare(&s.putMessage, `INSERT INTO messages (message_id, room_id, log_id, value) VALUES (?, ?, ?, ?)
		ON CONFLICT (message_id) DO UPDATE SET room_id = excluded.room_id, log_id = excluded.log_id, value = excluded.value`)
	prepare(&s.delMessage, `DELETE FROM messages WHERE message_id = ?`)
	prepare(&s.delRemotes, `DELETE FROM message_remotes WHERE message_id = ?`)
	prepare(&s.putRemote, `INSERT OR IGNORE INTO message_remotes (server, room_id, remote_message_id, message_id) VALUES (?, ?, ?, ?)`)
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Path is the database file's path.
func (s *SQLite) Path() string { return s.path }

// Load implements Store.
func (s *SQLite) Load(ctx context.Context, visit func(Entry) error) error {
	reader := s.reader
	if !s.snapshot {
		reader = s.db // what Apply wrote last, on the same connection
	}
	rows, err := reader.QueryContext(ctx, `SELECT kind, id, value FROM entries`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry Entry
		if err := rows.Scan(&entry.Kind, &entry.ID, &entry.Value); err != nil {
			return err
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Apply implements Store, in one transaction.
func (s *SQLite) Apply(ctx context.Context, batch Batch) error {
	if s.snapshot {
		return errors.New("store: a snapshot is read-only")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The statements were prepared on the one connection, which the
	// transaction uses too.
	stmt := tx.Stmt
	for _, entry := range batch.Entries {
		if entry.Value == nil {
			_, err = stmt(s.delEntry).Exec(entry.Kind, entry.ID)
		} else {
			_, err = stmt(s.putEntry).Exec(entry.Kind, entry.ID, entry.Value)
		}
		if err != nil {
			return err
		}
	}
	for _, r := range batch.Records {
		if err := s.applyRecord(stmt, r); err != nil {
			return err
		}
	}
	for _, m := range batch.Messages {
		if _, err := stmt(s.delRemotes).Exec(m.MessageID); err != nil {
			return err
		}
		if m.Value == nil {
			_, err = stmt(s.delMessage).Exec(m.MessageID)
		} else {
			_, err = stmt(s.putMessage).Exec(m.MessageID, m.RoomID, int64(m.LogID), m.Value)
			for _, remote := range m.Remotes {
				if err == nil {
					_, err = stmt(s.putRemote).Exec(remote.Server, remote.RoomID, remote.MessageID, m.MessageID)
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// applyRecord writes or deletes one record and its rows by room.
func (s *SQLite) applyRecord(stmt func(*sql.Stmt) *sql.Stmt, r Record) error {
	if r.Raw == nil {
		var rooms string
		switch err := stmt(s.recordRooms).QueryRow(int64(r.LogID)).Scan(&rooms); err {
		case sql.ErrNoRows:
			return nil
		case nil:
		default:
			return err
		}
		ids, err := decodeRooms(rooms)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := stmt(s.delRecordRooms).Exec(id, int64(r.LogID)); err != nil {
				return err
			}
		}
		_, err = stmt(s.delRecord).Exec(int64(r.LogID))
		return err
	}
	rooms, err := json.Marshal(r.RoomIDs)
	if err != nil {
		return err
	}
	if r.RoomIDs == nil {
		rooms = []byte("[]")
	}
	if _, err := stmt(s.putRecord).Exec(int64(r.LogID), int(r.Kind), rooms, r.MessageID, int64(r.PrevLogID), r.Link, r.LinkRoom, r.Raw); err != nil {
		return err
	}
	for _, id := range r.RoomIDs {
		if _, err := stmt(s.putRecordRoom).Exec(id, int64(r.LogID), int(r.Kind)); err != nil {
			return err
		}
	}
	return nil
}

// decodeRooms decodes a record's room_ids, a JSON array of strings: most
// hold no escape, and are read without a decoder.
func decodeRooms(rooms string) ([]string, error) {
	if inner, ok := strings.CutPrefix(rooms, `["`); ok && !strings.ContainsRune(rooms, '\\') {
		if inner, ok = strings.CutSuffix(inner, `"]`); ok {
			return strings.Split(inner, `","`), nil
		}
	}
	if rooms == "[]" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(rooms), &ids); err != nil {
		return nil, fmt.Errorf("record rooms %q: %w", rooms, err)
	}
	return ids, nil
}

// query returns the read pool's statement of the SQL query, preparing it
// the first time.
func (s *SQLite) query(ctx context.Context, query string) (*sql.Stmt, error) {
	if tx, ok := ctx.Value(readTx{}).(*sql.Tx); ok {
		// The read's own, which the transaction closes. One not prepared
		// yet is prepared on the transaction's connection: preparing it on
		// the pool would wait for a connection, which reads in
		// transactions may hold every one of.
		if stmt, ok := s.queries.Load(query); ok {
			return tx.StmtContext(ctx, stmt.(*sql.Stmt)), nil
		}
		return tx.PrepareContext(ctx, query)
	}
	return s.prepared(ctx, query)
}

// prepared is query's statement, prepared once on the reader.
func (s *SQLite) prepared(ctx context.Context, query string) (*sql.Stmt, error) {
	if stmt, ok := s.queries.Load(query); ok {
		return stmt.(*sql.Stmt), nil
	}
	stmt, err := s.reader.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if other, loaded := s.queries.LoadOrStore(query, stmt); loaded {
		stmt.Close()
		return other.(*sql.Stmt), nil
	}
	return stmt, nil
}

// readTx is the context key of a read transaction (inOneRead), whose
// statements query uses.
type readTx struct{}

// inOneRead returns ctx for a read of several statements that answer from
// one state of the database, as History does: in one read transaction on a
// connection of the read pool, which done ends. A snapshot reads in one
// transaction already.
func (s *SQLite) inOneRead(ctx context.Context) (_ context.Context, done func(), err error) {
	if s.snapshot {
		return ctx, func() {}, nil
	}
	tx, err := s.read.BeginTx(ctx, nil)
	if err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, readTx{}, tx), func() { _ = tx.Rollback() }, nil
}

// recordColumns are the columns of a record a query reads, with raw, and
// without it.
const (
	recordColumns           = `log_id, kind, room_ids, message_id, prev_log_id, link, link_room, raw`
	recordColumnsWithoutRaw = `log_id, kind, room_ids, message_id, prev_log_id, link, link_room, NULL`
)

// scanRecords reads the records a query returns.
func scanRecords(rows *sql.Rows) ([]Record, error) {
	defer rows.Close()
	var records []Record
	for rows.Next() {
		var r Record
		var logID, prev int64
		var rooms string
		if err := rows.Scan(&logID, &r.Kind, &rooms, &r.MessageID, &prev, &r.Link, &r.LinkRoom, &r.Raw); err != nil {
			return nil, err
		}
		r.LogID, r.PrevLogID = apron.LogID(logID), apron.LogID(prev)
		var err error
		if r.RoomIDs, err = decodeRooms(rooms); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// kindFilter is a query's condition on the kinds of records, "" for none.
func kindFilter(column string, kinds []Kind) string {
	if len(kinds) == 0 {
		return ""
	}
	parts := make([]string, len(kinds))
	for i, k := range kinds {
		parts[i] = fmt.Sprint(int(k))
	}
	return " AND " + column + " IN (" + strings.Join(parts, ", ") + ")"
}

// History implements History. The whole log is one range of records' log
// IDs; rooms' logs are read each by its rows by room, from the end the
// slice starts at, at most Limit+1 log_ids of each, which merge into the
// slice, whose records are then read by log_id.
func (s *SQLite) History(ctx context.Context, p HistoryParams) (HistoryResult, error) {
	lower, upper := bounds(p)
	order := "ASC"
	if !forward(p) {
		order = "DESC"
	}
	limit := int64(-1)
	if p.Limit > 0 {
		limit = int64(p.Limit) + 1
	}
	columns := recordColumns
	if p.WithoutRaw {
		columns = recordColumnsWithoutRaw
	}
	var records []Record
	var more bool
	if !p.AllRooms && len(p.RoomIDs) == 0 {
		return HistoryResult{}, nil
	}
	if p.AllRooms {
		stmt, err := s.query(ctx, `SELECT `+columns+` FROM records WHERE log_id BETWEEN ? AND ?`+kindFilter("kind", p.Kinds)+` ORDER BY log_id `+order+` LIMIT ?`)
		if err != nil {
			return HistoryResult{}, err
		}
		rows, err := stmt.QueryContext(ctx, int64(lower), int64(upper), limit)
		if err != nil {
			return HistoryResult{}, err
		}
		if records, err = scanRecords(rows); err != nil {
			return HistoryResult{}, err
		}
		if more = p.Limit > 0 && len(records) > p.Limit; more {
			records = records[:p.Limit]
		}
		if !forward(p) {
			slices.Reverse(records)
		}
	} else {
		// The rooms' slices, and their records, from one state: a batch
		// applied between two of them would leave a record of the first
		// out of a page with a later one of the second.
		query := `SELECT log_id FROM record_rooms WHERE room_id = ? AND log_id BETWEEN ? AND ?` + kindFilter("kind", p.Kinds) + ` ORDER BY log_id ` + order + ` LIMIT ?`
		// Prepared on the pool before the transaction holds a connection.
		if _, err := s.prepared(ctx, query); err != nil {
			return HistoryResult{}, err
		}
		ctx, done, err := s.inOneRead(ctx)
		if err != nil {
			return HistoryResult{}, err
		}
		defer done()
		stmt, err := s.query(ctx, query)
		if err != nil {
			return HistoryResult{}, err
		}
		lists := make([][]apron.LogID, 0, len(p.RoomIDs))
		for _, room := range p.RoomIDs {
			ids, err := scanIDs(stmt.QueryContext(ctx, room, int64(lower), int64(upper), limit))
			if err != nil {
				return HistoryResult{}, err
			}
			if !forward(p) {
				slices.Reverse(ids)
			}
			lists = append(lists, ids)
		}
		var ids []apron.LogID
		ids, more = mergeIDs(lists, forward(p), p.Limit, nil)
		if records, err = s.records(ctx, columns, ids); err != nil {
			return HistoryResult{}, err
		}
	}
	return result(records, more), nil
}

// scanIDs reads the log_ids a query returns.
func scanIDs(rows *sql.Rows, err error) ([]apron.LogID, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []apron.LogID
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, apron.LogID(id))
	}
	return ids, rows.Err()
}

// recordsPerQuery bounds the log_ids one query reads records by.
const recordsPerQuery = 500

// records reads the records of log_ids, in ascending order.
func (s *SQLite) records(ctx context.Context, columns string, logIDs []apron.LogID) ([]Record, error) {
	records := make([]Record, 0, len(logIDs))
	for chunk := range slices.Chunk(logIDs, recordsPerQuery) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = int64(id)
		}
		stmt, err := s.query(ctx, `SELECT `+columns+` FROM records WHERE log_id IN (?`+strings.Repeat(", ?", len(chunk)-1)+`)`)
		if err != nil {
			return nil, err
		}
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return nil, err
		}
		got, err := scanRecords(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, got...)
	}
	slices.SortFunc(records, func(a, b Record) int { return cmp.Compare(a.LogID, b.LogID) })
	return records, nil
}

// Records implements History.
func (s *SQLite) Records(ctx context.Context, logIDs ...apron.LogID) ([]Record, error) {
	ids := slices.Compact(slices.Sorted(slices.Values(logIDs)))
	return s.records(ctx, recordColumns, ids)
}

// MessageRecords implements History.
func (s *SQLite) MessageRecords(ctx context.Context, messageIDs ...string) ([]Record, error) {
	var records []Record
	err := s.byMessage(ctx, `SELECT `+recordColumns+` FROM records WHERE message_id IN `, messageIDs, func(rows *sql.Rows) error {
		got, err := scanRecords(rows)
		records = append(records, got...)
		return err
	})
	slices.SortFunc(records, func(a, b Record) int { return cmp.Compare(a.LogID, b.LogID) })
	return records, err
}

// byMessage runs query, which ends with "IN ", for these message_ids, a
// chunk at a time, and calls scan with each chunk's rows, which it closes.
func (s *SQLite) byMessage(ctx context.Context, query string, messageIDs []string, scan func(*sql.Rows) error) error {
	ids := slices.Compact(slices.Sorted(slices.Values(messageIDs)))
	for chunk := range slices.Chunk(ids, recordsPerQuery) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		stmt, err := s.query(ctx, query+`(?`+strings.Repeat(", ?", len(chunk)-1)+`)`)
		if err != nil {
			return err
		}
		rows, err := stmt.QueryContext(ctx, args...)
		if err != nil {
			return err
		}
		err = scan(rows)
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// withRemotes adds their remote IDs to messages, which are in ascending
// message_id order.
func (s *SQLite) withRemotes(ctx context.Context, messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = m.MessageID
	}
	return s.byMessage(ctx, `SELECT message_id, server, room_id, remote_message_id FROM message_remotes WHERE message_id IN `, ids, func(rows *sql.Rows) error {
		for rows.Next() {
			var id string
			var r Remote
			if err := rows.Scan(&id, &r.Server, &r.RoomID, &r.MessageID); err != nil {
				return err
			}
			if i, ok := slices.BinarySearchFunc(messages, id, func(m Message, id string) int { return cmp.Compare(m.MessageID, id) }); ok {
				messages[i].Remotes = append(messages[i].Remotes, r)
			}
		}
		return rows.Err()
	})
}

// scanMessages reads the messages rows hold.
func scanMessages(rows *sql.Rows, messages []Message) ([]Message, error) {
	for rows.Next() {
		var m Message
		var logID int64
		if err := rows.Scan(&m.MessageID, &m.RoomID, &logID, &m.Value); err != nil {
			return messages, err
		}
		m.LogID = apron.LogID(logID)
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// sortRemotes orders each message's remote IDs.
func sortRemotes(messages []Message) {
	for _, m := range messages {
		slices.SortFunc(m.Remotes, func(a, b Remote) int {
			return cmp.Or(cmp.Compare(a.Server, b.Server), cmp.Compare(a.RoomID, b.RoomID), cmp.Compare(a.MessageID, b.MessageID))
		})
	}
}

// Messages implements History.
func (s *SQLite) Messages(ctx context.Context, messageIDs ...string) ([]Message, error) {
	var messages []Message
	err := s.byMessage(ctx, `SELECT message_id, room_id, log_id, value FROM messages WHERE message_id IN `, messageIDs, func(rows *sql.Rows) error {
		var err error
		messages, err = scanMessages(rows, messages)
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(messages, func(a, b Message) int { return cmp.Compare(a.MessageID, b.MessageID) })
	if err := s.withRemotes(ctx, messages); err != nil {
		return nil, err
	}
	sortRemotes(messages)
	return messages, nil
}

// ScanMessages implements History.
func (s *SQLite) ScanMessages(ctx context.Context, after string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = -1
	}
	stmt, err := s.query(ctx, `SELECT message_id, room_id, log_id, value FROM messages WHERE message_id > ? ORDER BY message_id LIMIT ?`)
	if err != nil {
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx, after, limit)
	if err != nil {
		return nil, err
	}
	messages, err := scanMessages(rows, nil)
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err := s.withRemotes(ctx, messages); err != nil {
		return nil, err
	}
	sortRemotes(messages)
	return messages, nil
}

// Remote implements History.
func (s *SQLite) Remote(ctx context.Context, r Remote) ([]string, error) {
	return s.messageIDs(ctx, `SELECT message_id FROM message_remotes WHERE server = ? AND room_id = ? AND remote_message_id = ? ORDER BY message_id`, r.Server, r.RoomID, r.MessageID)
}

// RemoteMessages implements History.
func (s *SQLite) RemoteMessages(ctx context.Context, server string) ([]string, error) {
	return s.messageIDs(ctx, `SELECT DISTINCT message_id FROM message_remotes WHERE server = ? ORDER BY message_id`, server)
}

// messageIDs reads the message_ids a query returns.
func (s *SQLite) messageIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	stmt, err := s.query(ctx, query)
	if err != nil {
		return nil, err
	}
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Close implements Store, closing the database, and releasing the lock
// Lock took.
func (s *SQLite) Close() error {
	s.queries.Range(func(_, stmt any) bool {
		stmt.(*sql.Stmt).Close()
		return true
	})
	var err error
	if s.snapshot {
		_, err = s.conn.ExecContext(context.Background(), `ROLLBACK`)
		if connErr := s.conn.Close(); err == nil {
			err = connErr
		}
	} else {
		err = s.read.Close()
	}
	if dbErr := s.db.Close(); err == nil {
		err = dbErr
	}
	if s.lock != nil {
		if lockErr := s.lock.Close(); err == nil {
			err = lockErr
		}
	}
	return err
}

// OpenSQLiteReader opens the database at path to read only, as it is now
// (OpenReader): in one read transaction on a connection of its own, which
// writes do not wait for. Close ends the transaction. While it is open,
// SQLite cannot checkpoint its write-ahead log past it, which grows with
// what is written meanwhile.
func OpenSQLiteReader(ctx context.Context, path string) (Reader, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path)+"&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	// The transaction is the connection's, which the reader holds.
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	var n int
	if _, err = conn.ExecContext(ctx, `BEGIN`); err == nil {
		// A transaction reads from its first read on, in WAL mode.
		err = conn.QueryRowContext(ctx, `SELECT count(*) FROM entries`).Scan(&n)
	}
	if err != nil {
		conn.Close()
		db.Close()
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return snapshot{&SQLite{path: path, db: db, reader: conn, conn: conn, snapshot: true}}, nil
}

// snapshot is a Reader of OpenSQLiteReader's: the SQLite as no more than
// one, so that it is not a Store.
type snapshot struct{ Reader }
