package msgdb

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xiaotianxt/tg/internal/sqlcipher"
)

func TestLikeContainsEscapesWildcards(t *testing.T) {
	cases := map[string]string{
		"needle": "%needle%",
		"100%_":  `%100\%\_%`,
		`a\b`:    `%a\\b%`,
		"":       "%%",
		"吃饭%":    `%吃饭\%%`,
	}
	for in, want := range cases {
		if got := LikeContains(in); got != want {
			t.Errorf("LikeContains(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQuoteIdent(t *testing.T) {
	if got := QuoteIdent(`a"b`); got != `"a""b"` {
		t.Errorf("got %s", got)
	}
}

func TestOrderKeyNullFirstThenRowID(t *testing.T) {
	null := OrderKey{RowID: 9}
	a := OrderKey{Seq: 5, HasSeq: true, RowID: 2}
	b := OrderKey{Seq: 5, HasSeq: true, RowID: 3}
	if null.Compare(a) >= 0 || a.Compare(b) >= 0 || b.Compare(a) <= 0 || a.Compare(a) != 0 {
		t.Error("order key comparison broken")
	}
	rows := []Row{{Key: a}, {Key: null}, {Key: b}}
	SortRows(rows, Newest)
	if rows[0].Key != b || rows[2].Key != null {
		t.Errorf("newest order: %+v", rows)
	}
}

// likeMatch must agree with SQL LIKE on uncompressed rows: substring,
// ASCII case-insensitive, wildcards literal, all or any term.
func TestLikeMatchFollowsSQLLike(t *testing.T) {
	cases := []struct {
		body     string
		terms    []string
		matchAny bool
		want     bool
	}{
		{"<msg><WCPayInfo>", []string{"wcpayinfo"}, false, true},
		{"<msg><wcpayinfo>", []string{"WCPAYINFO"}, false, true},
		{"收款 ÄB", []string{"äb"}, false, false}, // non-ASCII letters keep their case
		{"收款 ÄB", []string{"收款"}, false, true},
		{"100%", []string{"0%"}, false, true},
		{"100", []string{"1%0"}, false, false}, // % is literal
		{"alpha beta", []string{"alpha", "gamma"}, false, false},
		{"alpha beta", []string{"alpha", "gamma"}, true, true},
		{"alpha beta", []string{"delta", "gamma"}, true, false},
	}
	for _, c := range cases {
		if got := likeMatch(c.body, c.terms, c.matchAny); got != c.want {
			t.Errorf("likeMatch(%q, %q, any=%v) = %v, want %v", c.body, c.terms, c.matchAny, got, c.want)
		}
	}
}

// TestScanSinceKeepsSkewedSortSeq pins the slack in SortSeqSince: --since
// filters on create_time, and the sort_seq bound that lets SQLite use the
// index must not drop a row whose sort_seq is somewhat earlier than its
// create_time.
func TestScanSinceKeepsSkewedSortSeq(t *testing.T) {
	conn, err := sqlcipher.Open(filepath.Join(t.TempDir(), "m.db"), sqlcipher.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const table = "Msg_t"
	for _, sql := range []string{
		"CREATE TABLE " + table + "(local_id INTEGER PRIMARY KEY, local_type INTEGER, sort_seq INTEGER, create_time INTEGER, " +
			SenderCol + " INTEGER, " + BodyCol + " TEXT, " + MarkerCol + " INTEGER)",
		"CREATE INDEX " + table + "_SORTSEQ ON " + table + "(sort_seq)",
	} {
		if err := conn.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	const since = 1_700_000_000
	rows := []struct {
		id, createTime, sortSeq int64
	}{
		{1, since - 100, (since - 100) * 1000}, // before since
		{2, since, since * 1000},
		{3, since + 10, (since + 10 - 3600) * 1000}, // sort_seq an hour early
		{4, since + 20, (since + 20 + 224) * 1000},  // sort_seq later, as observed
	}
	for _, r := range rows {
		if err := conn.Exec(fmt.Sprintf("INSERT INTO %s VALUES (%d, 1, %d, %d, 0, 'm', 0)", table, r.id, r.sortSeq, r.createTime)); err != nil {
			t.Fatal(err)
		}
	}
	schema, ok, err := TableSchema(conn, table)
	if err != nil || !ok || !schema.HasSortSeq {
		t.Fatalf("schema %+v ok=%v err=%v", schema, ok, err)
	}
	for _, limit := range []int{0, 10} {
		var got []int64
		err := ScanTable(conn, "m.db", Table{Name: table, Schema: schema}, nil,
			ScanOptions{Since: At(since), Limit: limit, Order: Oldest}, func(r Row) error {
				got = append(got, r.RowID)
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, []int64{2, 3, 4}) {
			t.Errorf("limit %d: got rows %v, want [2 3 4]", limit, got)
		}
	}
}
