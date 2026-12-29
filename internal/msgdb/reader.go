package msgdb

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xiaotianxt/tg/internal/decode"
	"github.com/xiaotianxt/tg/internal/sqlcipher"
	"github.com/xiaotianxt/tg/internal/store"
	"github.com/xiaotianxt/tg/internal/strsearch"
)

// Order is which end of a message range comes first. Paging counts from
// that end, so it also decides which messages a page holds.
type Order int

const (
	Newest Order = iota
	Oldest
)

func (o Order) String() string {
	if o == Oldest {
		return "oldest"
	}
	return "newest"
}

func (o Order) sql() string {
	if o == Oldest {
		return "ASC"
	}
	return "DESC"
}

// OrderKey is a row's display order within one table: (order column,
// rowid). The order column is sort_seq or create_time and is not unique, so
// the rowid completes the key. Walking the single-column order index
// backwards orders ties by descending rowid, so sorting rows read in rowid
// order by this key reproduces the index walk exactly. NULL sorts first.
type OrderKey struct {
	Seq    int64
	HasSeq bool
	RowID  int64
}

// Compare orders keys ascending.
func (k OrderKey) Compare(o OrderKey) int {
	if k.HasSeq != o.HasSeq {
		if k.HasSeq {
			return 1
		}
		return -1
	}
	if c := cmp.Compare(k.Seq, o.Seq); c != 0 {
		return c
	}
	return cmp.Compare(k.RowID, o.RowID)
}

// Row is one raw message row.
type Row struct {
	// LocalID is the local_id column; HasLocalID is false when the table has
	// no such column or the value is NULL. Callers that need an id for every
	// row (query) fall back to RowID.
	LocalID    int64
	HasLocalID bool
	RowID      int64
	// LocalType is the full stored type, -1 when NULL.
	LocalType  int64
	CreateTime int64
	// SenderRowID is the raw sender column (0 when NULL); Sender is its
	// Name2Id username, "" when unknown.
	SenderRowID int64
	Sender      string
	// Body is the message body, decompressed when the compression marker
	// says so; NULL and undecodable bodies are "".
	Body string
	// Packed is the packed metadata blob; nil when the table lacks it.
	Packed []byte
	Key    OrderKey
}

// Bound is an optional integer bound.
type Bound struct {
	At  int64
	Set bool
}

// At returns a set bound.
func At(v int64) Bound { return Bound{At: v, Set: true} }

// Clause is an extra WHERE condition with its bound arguments. SQL may use
// the quoted column variables of this package (BodyCol and so on).
type Clause struct {
	SQL  string
	Args []any
}

// ScanOptions selects rows of one table. Every row read has create_time > 0.
type ScanOptions struct {
	// Since is inclusive, Until exclusive, on create_time.
	Since, Until Bound
	// FilterSenders restricts rows to SenderRowIDs (Name2Id rowids of this
	// shard). An empty list matches nothing.
	FilterSenders bool
	SenderRowIDs  []int64
	// BodyLike are raw substrings matched, like SQL LIKE (ASCII
	// case-insensitive, wildcards literal), against the body as Row.Body
	// holds it; all must match, or any with BodyLikeAny. Uncompressed rows are
	// filtered in SQL; compressed rows can only be matched after
	// decompression, so SQL keeps them and ScanTable filters them.
	BodyLike    []string
	BodyLikeAny bool
	// Where are extra conditions, ANDed.
	Where []Clause
	// RowIDStart (inclusive) and RowIDEnd (exclusive) cut the table into
	// disjoint ranges for parallel whole-table scans.
	RowIDStart, RowIDEnd Bound
	// Order is the direction a Limit counts from and rows are sorted in.
	Order Order
	// Limit > 0 pushes `ORDER BY <order col> LIMIT n` down so the index walk
	// can stop early. Otherwise the table is read in rowid order, which reads
	// each page once, and callers sort afterwards (ReadTable does).
	Limit int
	// KeysOnly leaves Body and Packed empty and skips reading them, which is
	// most of a row's size; a Fetcher reads the full row later. It cannot be
	// combined with BodyLike, which matches compressed bodies after SQL.
	KeysOnly bool
}

// ScanTable streams the selected rows of one table to yield, in index order
// with a Limit and rowid order without. label names the shard in errors.
func ScanTable(conn *sqlcipher.Conn, label string, t Table, name2id map[int64]string, o ScanOptions, yield func(Row) error) error {
	if o.FilterSenders && len(o.SenderRowIDs) == 0 {
		return nil
	}
	if o.KeysOnly && len(o.BodyLike) > 0 {
		panic("msgdb: KeysOnly cannot match BodyLike against compressed bodies")
	}
	orderCol := t.Schema.OrderColumn()

	where := []string{"create_time > 0"}
	var args []any
	add := func(sql string, a ...any) {
		where = append(where, sql)
		args = append(args, a...)
	}
	if o.Since.Set {
		add("create_time >= ?", o.Since.At)
		if t.Schema.HasSortSeq {
			// create_time has no index, so without this every table is
			// walked whole to find that nothing is recent. See SortSeqSince.
			add("sort_seq >= ?", SortSeqSince(o.Since.At))
		}
	}
	if o.Until.Set {
		add("create_time < ?", o.Until.At)
	}
	if o.RowIDStart.Set {
		add("rowid >= ?", o.RowIDStart.At)
	}
	if o.RowIDEnd.Set {
		add("rowid < ?", o.RowIDEnd.At)
	}
	if o.FilterSenders {
		a := make([]any, len(o.SenderRowIDs))
		for i, id := range o.SenderRowIDs {
			a[i] = id
		}
		add(SenderCol+" IN ("+placeholders(len(a))+")", a...)
	}
	if len(o.BodyLike) > 0 {
		parts := make([]string, len(o.BodyLike))
		a := make([]any, len(o.BodyLike))
		for i, s := range o.BodyLike {
			parts[i] = BodyCol + ` LIKE ? ESCAPE '\'`
			a[i] = LikeContains(s)
		}
		joiner := " AND "
		if o.BodyLikeAny {
			joiner = " OR "
		}
		add("("+MarkerCol+" = "+strconv.Itoa(compressedMarker)+" OR "+strings.Join(parts, joiner)+")", a...)
	}
	for _, c := range o.Where {
		add("("+c.SQL+")", c.Args...)
	}
	// Compressed rows are filtered after SQL, so with BodyLike the limit
	// counts rows that passed that filter instead of being pushed down.
	order := ""
	if o.Limit > 0 {
		order = " ORDER BY " + orderCol + " " + o.Order.sql()
		if len(o.BodyLike) == 0 {
			order += " LIMIT " + strconv.Itoa(o.Limit)
		}
	}
	sql := "SELECT " + rowSelect(t.Schema, o.KeysOnly) + " FROM " + QuoteIdent(t.Name) +
		" WHERE " + strings.Join(where, " AND ") + order

	st, err := conn.Prepare(sql)
	if err != nil {
		return fmt.Errorf("Prepare messages from %s: %w", label, err)
	}
	defer st.Finalize()
	if err := st.Bind(args...); err != nil {
		return fmt.Errorf("Query messages from %s: %w", label, err)
	}
	var vals [rowColumns]sqlcipher.Value
	yielded := 0
	for {
		if o.Limit > 0 && yielded == o.Limit {
			return nil
		}
		ok, err := st.Step()
		if err != nil {
			return fmt.Errorf("Read messages from %s: %w", label, err)
		}
		if !ok {
			return nil
		}
		row, compressed, err := readRow(st, &vals, name2id)
		if err != nil {
			return fmt.Errorf("Read messages from %s: %w", label, err)
		}
		if compressed && len(o.BodyLike) > 0 && !likeMatch(row.Body, o.BodyLike, o.BodyLikeAny) {
			continue
		}
		if err := yield(row); err != nil {
			return err
		}
		yielded++
	}
}

// rowColumns is the column count of rowSelect.
const rowColumns = 9

// rowSelect is the column list readRow decodes. keysOnly selects NULL for the
// body, its compression marker and the packed metadata.
func rowSelect(s Schema, keysOnly bool) string {
	localID, body, marker, packed := "NULL", BodyCol, MarkerCol, "NULL"
	if s.HasLocalID {
		localID = "local_id"
	}
	if s.HasPackedMeta {
		packed = PackedCol
	}
	if keysOnly {
		body, marker, packed = "NULL", "NULL", "NULL"
	}
	return localID + ", local_type, create_time, " + body + ", " + marker + ", " +
		SenderCol + ", " + packed + ", " + s.OrderColumn() + ", rowid"
}

// Fetcher reads single rows of one table by rowid, with the columns and
// decoding ScanTable uses. It is not safe for concurrent use.
type Fetcher struct {
	st      *sqlcipher.Stmt
	label   string
	name2id map[int64]string
	vals    [rowColumns]sqlcipher.Value
}

// NewFetcher prepares row lookups on t. label names the shard in errors.
func NewFetcher(conn *sqlcipher.Conn, label string, t Table, name2id map[int64]string) (*Fetcher, error) {
	st, err := conn.Prepare("SELECT " + rowSelect(t.Schema, false) + " FROM " + QuoteIdent(t.Name) + " WHERE rowid = ?")
	if err != nil {
		return nil, fmt.Errorf("Prepare message lookup in %s: %w", label, err)
	}
	return &Fetcher{st: st, label: label, name2id: name2id}, nil
}

// Fetch reads the row with this rowid. The caller found the rowid on the
// same read snapshot, so a missing row is an error.
func (f *Fetcher) Fetch(rowid int64) (Row, error) {
	defer f.st.Reset()
	if err := f.st.Bind(rowid); err != nil {
		return Row{}, fmt.Errorf("Look up message in %s: %w", f.label, err)
	}
	ok, err := f.st.Step()
	if err != nil {
		return Row{}, fmt.Errorf("Look up message in %s: %w", f.label, err)
	}
	if !ok {
		return Row{}, fmt.Errorf("Message rowid %d vanished from %s within one snapshot", rowid, f.label)
	}
	row, _, err := readRow(f.st, &f.vals, f.name2id)
	if err != nil {
		return Row{}, fmt.Errorf("Look up message in %s: %w", f.label, err)
	}
	return row, nil
}

// Close finalizes the lookup statement.
func (f *Fetcher) Close() { f.st.Finalize() }

// readRow also reports whether the body was stored compressed.
func readRow(st *sqlcipher.Stmt, vals *[rowColumns]sqlcipher.Value, name2id map[int64]string) (Row, bool, error) {
	st.Row(vals[:])
	optInt := func(i int) (int64, bool, error) {
		switch v := &vals[i]; v.Type() {
		case sqlcipher.TypeNull:
			return 0, false, nil
		case sqlcipher.TypeInteger:
			return v.Int64(), true, nil
		default:
			return 0, false, fmt.Errorf("column %d (%s) is not an integer", i, st.ColumnName(i))
		}
	}
	var r Row
	var err error
	var ok bool
	if r.LocalID, r.HasLocalID, err = optInt(0); err != nil {
		return r, false, err
	}
	if r.LocalType, ok, err = optInt(1); err != nil {
		return r, false, err
	} else if !ok {
		r.LocalType = -1
	}
	if r.CreateTime, _, err = optInt(2); err != nil {
		return r, false, err
	}
	marker, hasMarker, err := optInt(4)
	if err != nil {
		return r, false, err
	}
	compressed := hasMarker && marker == compressedMarker
	if r.Body, err = readBody(&vals[3], compressed); err != nil {
		return r, false, err
	}
	if r.SenderRowID, _, err = optInt(5); err != nil {
		return r, false, err
	}
	r.Sender = name2id[r.SenderRowID]
	if vals[6].Type() != sqlcipher.TypeNull {
		r.Packed = vals[6].Blob()
		if r.Packed == nil {
			r.Packed = []byte{}
		}
	}
	if r.Key.Seq, r.Key.HasSeq, err = optInt(7); err != nil {
		return r, false, err
	}
	r.Key.RowID = vals[8].Int64()
	r.RowID = r.Key.RowID
	return r, compressed, nil
}

// likeMatch applies BodyLike terms to a decompressed body the way SQL LIKE
// with escaped wildcards matches them: substring, ASCII case-insensitive.
func likeMatch(body string, terms []string, matchAny bool) bool {
	lower := asciiLower(body)
	for _, t := range terms {
		if strsearch.Contains(lower, asciiLower(t)) == matchAny {
			return matchAny
		}
	}
	return !matchAny
}

// LikeMatch reports whether text contains term as BodyLike matches it.
func LikeMatch(text, term string) bool { return likeMatch(text, []string{term}, false) }

// asciiLower lowers ASCII letters only, as SQLite's LIKE folds case; other
// bytes, including UTF-8 sequences, are kept.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if 'A' <= b[j] && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// readBody reads the body column. A compressed body must be stored as bytes
// and decodes to "" when decompression fails; an uncompressed body is text,
// bytes that are valid UTF-8 (else ""), or NULL (""). Other types fail.
func readBody(v *sqlcipher.Value, compressed bool) (string, error) {
	t := v.Type()
	if compressed {
		if t != sqlcipher.TypeBlob && t != sqlcipher.TypeText {
			return "", fmt.Errorf("compressed message body has invalid column type")
		}
		s, _ := decode.Decompress(v.Blob())
		return s, nil
	}
	switch t {
	case sqlcipher.TypeNull:
		return "", nil
	case sqlcipher.TypeText:
		return v.Text(), nil
	case sqlcipher.TypeBlob:
		b := v.Text()
		if !utf8.ValidString(b) {
			return "", nil
		}
		return b, nil
	default:
		return "", fmt.Errorf("message body has invalid column type")
	}
}

// ReadTable collects ScanTable's rows sorted in o.Order by OrderKey.
func ReadTable(conn *sqlcipher.Conn, label string, t Table, name2id map[int64]string, o ScanOptions) ([]Row, error) {
	var rows []Row
	err := ScanTable(conn, label, t, name2id, o, func(r Row) error {
		rows = append(rows, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	SortRows(rows, o.Order)
	return rows, nil
}

// SortRows sorts rows of one table by OrderKey in order. Keys are unique.
func SortRows(rows []Row, order Order) {
	slices.SortFunc(rows, func(a, b Row) int {
		if order == Newest {
			return b.Key.Compare(a.Key)
		}
		return a.Key.Compare(b.Key)
	})
}

// SessionOptions selects one session's rows across every shard.
type SessionOptions struct {
	ScanOptions
	// Senders, when non-nil, restricts rows to these account usernames;
	// shards that know none of them contribute no rows. It replaces
	// ScanOptions.FilterSenders/SenderRowIDs, which are set per shard.
	Senders []string
	// HistoryStart also finds the session's earliest stored message time,
	// whatever the requested range.
	HistoryStart bool
}

// SessionRows is a session's rows from every shard merged by create_time in
// o.Order (stable, so ties keep shard then key order), not yet paged.
type SessionRows struct {
	Rows []Row
	// HistoryStart is the earliest stored message time when HasHistory.
	HistoryStart int64
	HasHistory   bool
}

// ReadSession reads one session's table in every chat and official-account
// shard (it lives in one of them). With a Limit, each
// shard returns up to Limit rows from the chosen end, so a caller paging
// with an offset passes offset+limit.
func ReadSession(st *store.Store, username string, jobs int, o SessionOptions) (SessionRows, error) {
	table := TableName(username)
	type shardRows struct {
		rows     []Row
		start    int64
		hasStart bool
	}
	per, err := EachDB(st, st.SessionShards(), jobs, func(label string, conn *sqlcipher.Conn) (shardRows, error) {
		var out shardRows
		schema, ok, err := TableSchema(conn, table)
		if err != nil || !ok {
			return out, err
		}
		t := Table{Name: table, Schema: schema}
		if o.HistoryStart {
			if out.start, out.hasStart, err = HistoryStart(conn, label, t); err != nil {
				return out, err
			}
		}
		so := o.ScanOptions
		if o.Senders != nil {
			ids, err := SenderRowIDs(conn, label, o.Senders)
			if err != nil {
				return out, err
			}
			if len(ids) == 0 {
				return out, nil
			}
			so.FilterSenders, so.SenderRowIDs = true, ids
		}
		name2id, err := LoadName2ID(conn)
		if err != nil {
			return out, err
		}
		out.rows, err = ReadTable(conn, label, t, name2id, so)
		return out, err
	})
	if err != nil {
		return SessionRows{}, err
	}
	var res SessionRows
	for _, s := range per {
		res.Rows = append(res.Rows, s.rows...)
		if s.hasStart && (!res.HasHistory || s.start < res.HistoryStart) {
			res.HistoryStart, res.HasHistory = s.start, true
		}
	}
	slices.SortStableFunc(res.Rows, func(a, b Row) int {
		if o.Order == Newest {
			return cmp.Compare(b.CreateTime, a.CreateTime)
		}
		return cmp.Compare(a.CreateTime, b.CreateTime)
	})
	return res, nil
}

// HistoryStart is the create_time of the table's first message in display
// order, found on the order index.
func HistoryStart(conn *sqlcipher.Conn, label string, t Table) (int64, bool, error) {
	var v int64
	ok, err := conn.QueryRow("SELECT create_time FROM "+QuoteIdent(t.Name)+
		" WHERE create_time > 0 ORDER BY "+t.Schema.OrderColumn()+" LIMIT 1", nil,
		func(st *sqlcipher.Stmt) error {
			var err error
			v, _, err = OptInt(st, 0)
			return err
		})
	if err != nil {
		return 0, false, fmt.Errorf("Earliest message in %s: %w", label, err)
	}
	return v, ok, nil
}

// RowIDBounds returns the table's min and max rowid; ok is false for an
// empty table. Two subqueries, because SQLite answers a lone min() or max()
// of the rowid from the b-tree edge but scans the table for both together.
func RowIDBounds(conn *sqlcipher.Conn, label, table string) (lo, hi int64, ok bool, err error) {
	q := QuoteIdent(table)
	var hasLo, hasHi bool
	_, err = conn.QueryRow("SELECT (SELECT min(rowid) FROM "+q+"), (SELECT max(rowid) FROM "+q+")", nil,
		func(st *sqlcipher.Stmt) error {
			lo, hasLo = st.ColumnInt64(0), !st.ColumnIsNull(0)
			hi, hasHi = st.ColumnInt64(1), !st.ColumnIsNull(1)
			return nil
		})
	if err != nil {
		return 0, 0, false, fmt.Errorf("Message rowid bounds in %s: %w", label, err)
	}
	return lo, hi, hasLo && hasHi, nil
}

// SortSeqBounds returns the table's smallest and largest sort_seq, two
// lookups on its sort_seq index; ok is false for an empty table.
func SortSeqBounds(conn *sqlcipher.Conn, label, table string) (lo, hi int64, ok bool, err error) {
	q := QuoteIdent(table)
	var hasLo, hasHi bool
	_, err = conn.QueryRow("SELECT (SELECT min(sort_seq) FROM "+q+"), (SELECT max(sort_seq) FROM "+q+")", nil,
		func(st *sqlcipher.Stmt) error {
			lo, hasLo = st.ColumnInt64(0), !st.ColumnIsNull(0)
			hi, hasHi = st.ColumnInt64(1), !st.ColumnIsNull(1)
			return nil
		})
	if err != nil {
		return 0, 0, false, fmt.Errorf("Message sort_seq bounds in %s: %w", label, err)
	}
	return lo, hi, hasLo && hasHi, nil
}

// CountRows counts the table's dated messages.
func CountRows(conn *sqlcipher.Conn, label, table string) (int64, error) {
	var n int64
	_, err := conn.QueryRow("SELECT COUNT(*) FROM "+QuoteIdent(table)+" WHERE create_time > 0", nil,
		func(st *sqlcipher.Stmt) error { n = st.ColumnInt64(0); return nil })
	if err != nil {
		return 0, fmt.Errorf("Count messages in %s: %w", label, err)
	}
	return max(n, 0), nil
}

// LatestCreateTime is the table's newest dated message time.
func LatestCreateTime(conn *sqlcipher.Conn, label, table string) (int64, bool, error) {
	var v int64
	var ok bool
	_, err := conn.QueryRow("SELECT MAX(create_time) FROM "+QuoteIdent(table)+" WHERE create_time > 0", nil,
		func(st *sqlcipher.Stmt) error {
			var err error
			v, ok, err = OptInt(st, 0)
			return err
		})
	if err != nil {
		return 0, false, fmt.Errorf("Read latest message in %s: %w", label, err)
	}
	return v, ok, nil
}

// ScanSenders streams (sender rowid, create_time) of every dated row with a
// non-zero sender, in rowid order: one pass that reads each table page once,
// for activity aggregates.
func ScanSenders(conn *sqlcipher.Conn, label, table string, fn func(sender, createTime int64)) error {
	sql := "SELECT " + SenderCol + ", create_time FROM " + QuoteIdent(table) +
		" NOT INDEXED WHERE create_time > 0 AND " + SenderCol + " IS NOT NULL AND " + SenderCol + " != 0"
	err := conn.Query(sql, nil, func(st *sqlcipher.Stmt) error {
		sender, _, err := OptInt(st, 0)
		if err != nil {
			return err
		}
		ct, _, err := OptInt(st, 1)
		if err != nil {
			return err
		}
		fn(sender, ct)
		return nil
	})
	if err != nil {
		return fmt.Errorf("Read member activity in %s: %w", label, err)
	}
	return nil
}

// sortSeqSlack is how far, in seconds, a row's sort_seq may fall below its
// create_time*1000 before SortSeqSince would miss it.
const sortSeqSlack = 24 * 60 * 60

// SortSeqSince is a lower bound on sort_seq for rows with create_time >=
// since, so the sort_seq index can stand in for the create_time index the
// tables lack.
//
// The client assigns sort_seq when it stores a message, as milliseconds
// times 1000 plus a counter, and create_time is when the message was sent;
// a message is never stored before it was sent, so sort_seq/1000 >=
// create_time. Across 1.26M rows of a real account every row satisfied it:
// all but 785 had sort_seq/1000 == create_time, and those 785 had sort_seq
// 1 to 224 seconds later. The bound keeps a day of slack below since anyway,
// so a clock skewed the other way by less than that still loses no row;
// create_time >= since stays in the query and decides the result.
func SortSeqSince(since int64) int64 {
	return (since - sortSeqSlack) * 1000
}
