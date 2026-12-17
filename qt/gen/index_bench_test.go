package gen

import (
	"database/sql"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestIndexBench compares the indexes a generated model could carry, on
// 200,000 rows: one tenant of 100,000 and 1,000 of 100. It runs only with
// -run IndexBench and QTOOLKIT_TEST_DSN, takes about a minute, and logs EXPLAIN and the
// median time of each query. The queries are the ones crud sends.
//
//	go test ./gen -run IndexBench -v
func TestIndexBench(b *testing.T) {
	dsn := benchDSN(b)
	db, err := sql.Open("mysql", dsn)
	require.NoError(b, err)
	defer db.Close()
	db.SetMaxOpenConns(1)

	defer func() { b.Fatalf("TEMP REPORT\n%s", strings.Join(lines, "\n")) }()
	var version string
	require.NoError(b, db.QueryRow("SELECT VERSION()").Scan(&version))
	report(b, "server %s", version)

	cols := `id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY, created_at datetime(3) NULL, updated_at datetime(3) NULL,
		deleted_at datetime(3) NULL, tenant_id bigint unsigned NOT NULL, status varchar(20) NOT NULL, title varchar(200) NOT NULL`
	exec := func(q string) {
		_, err := db.Exec(q)
		require.NoError(b, err, q)
	}
	exec("DROP TABLE IF EXISTS qt_bench_base")
	exec("CREATE TABLE qt_bench_base (" + cols + ")")
	// 5% soft-deleted; status a 70%, b 20%, c 9%, rare 1%.
	exec(`INSERT INTO qt_bench_base (created_at, updated_at, deleted_at, tenant_id, status, title)
		SELECT t.c, t.c, IF(RAND() < 0.05, t.c, NULL),
			IF(seq <= 100000, 1, 2 + (seq - 100001) % 1000),
			ELT(1 + (t.r >= 0.7) + (t.r >= 0.9) + (t.r >= 0.99), 'a', 'b', 'c', 'rare'),
			CONCAT('title ', seq)
		FROM (SELECT seq, RAND() AS r, '2026-01-01' + INTERVAL FLOOR(RAND() * 365 * 86400) SECOND AS c FROM seq_1_to_200000) t`)
	defer exec("DROP TABLE IF EXISTS qt_bench_base")

	type variant struct {
		name   string
		tenant bool
		keys   string
	}
	variants := []variant{
		{"tenant old (tenant_id, deleted_at, status)", true, "KEY i_t (tenant_id), KEY i_d (deleted_at), KEY i_s (status)"},
		{"tenant old, no deleted_at", true, "KEY i_t (tenant_id), KEY i_s (status)"},
		{"tenant new (tenant_id+created_at, tenant_id+status+created_at, deleted_at)", true, "KEY i_tc (tenant_id, created_at), KEY i_tsc (tenant_id, status, created_at), KEY i_d (deleted_at)"},
		{"tenant new, no deleted_at", true, "KEY i_tc (tenant_id, created_at), KEY i_tsc (tenant_id, status, created_at)"},
		{"plain old (deleted_at, status)", false, "KEY i_d (deleted_at), KEY i_s (status)"},
		{"plain new (created_at, status+created_at, deleted_at)", false, "KEY i_c (created_at), KEY i_sc (status, created_at), KEY i_d (deleted_at)"},
		{"plain new, no deleted_at", false, "KEY i_c (created_at), KEY i_sc (status, created_at)"},
	}
	for i, v := range variants {
		table := fmt.Sprintf("qt_bench_%d", i)
		exec("DROP TABLE IF EXISTS " + table)
		exec("CREATE TABLE " + table + " (" + cols + ", " + v.keys + ")")
		defer exec("DROP TABLE IF EXISTS " + table)
		exec("INSERT INTO " + table + " SELECT * FROM qt_bench_base")
		exec("ANALYZE TABLE " + table)

		scope := "deleted_at IS NULL"
		if v.tenant {
			scope = "tenant_id = %d AND " + scope
		}
		where := func(tenant int, extra string) string {
			w := scope
			if v.tenant {
				w = fmt.Sprintf(scope, tenant)
			}
			if extra != "" {
				w = strings.Replace(w, "deleted_at", extra+" AND deleted_at", 1)
			}
			return w
		}
		order := "ORDER BY created_at DESC, id DESC"
		type query struct{ name, sql string }
		qs := []query{
			{"list page 1", "SELECT * FROM %s WHERE " + where(1, "") + " " + order + " LIMIT 20"},
			{"list page 250", "SELECT * FROM %s WHERE " + where(1, "") + " " + order + " LIMIT 20 OFFSET 4980"},
			{"count", "SELECT count(*) FROM %s WHERE " + where(1, "")},
			{"filter common (a) page 1", "SELECT * FROM %s WHERE " + where(1, "status = 'a'") + " " + order + " LIMIT 20"},
			{"filter rare page 1", "SELECT * FROM %s WHERE " + where(1, "status = 'rare'") + " " + order + " LIMIT 20"},
			{"filter common count", "SELECT count(*) FROM %s WHERE " + where(1, "status = 'a'")},
		}
		if v.tenant {
			qs = append(qs, query{"small tenant list", "SELECT * FROM %s WHERE " + where(500, "") + " " + order + " LIMIT 20"})
		}
		report(b, "== %s", v.name)
		for _, q := range qs {
			stmt := fmt.Sprintf(q.sql, table)
			var times []time.Duration
			for range 7 {
				start := time.Now()
				rows, err := db.Query(stmt)
				require.NoError(b, err, stmt)
				for rows.Next() {
				}
				rows.Close()
				times = append(times, time.Since(start))
			}
			slices.Sort(times)
			report(b, "%-28s %8.2f ms  %s", q.name, float64(times[3].Microseconds())/1000, explain(b, db, stmt))
		}
	}
}

// explain is key, rows and Extra of the plan, in one line.
var lines []string

func report(b *testing.T, format string, args ...any) {
	b.Logf(format, args...)
	lines = append(lines, fmt.Sprintf(format, args...))
}

// explain is key, rows and Extra of the plan, in one line.
func explain(b *testing.T, db *sql.DB, stmt string) string {
	rows, err := db.Query("EXPLAIN " + stmt)
	require.NoError(b, err)
	defer rows.Close()
	cols, _ := rows.Columns()
	vals := make([]sql.NullString, len(cols))
	ptr := make([]any, len(cols))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	var out []string
	for rows.Next() {
		require.NoError(b, rows.Scan(ptr...))
		m := map[string]string{}
		for i, c := range cols {
			m[c] = vals[i].String
		}
		out = append(out, fmt.Sprintf("key=%s rows=%s [%s]", m["key"], m["rows"], m["Extra"]))
	}
	return strings.Join(out, " | ")
}

func benchDSN(b *testing.T) string {
	if f := flag.Lookup("test.run"); f == nil || !strings.Contains(f.Value.String(), "IndexBench") {
		b.Skip("run it with -run IndexBench")
	}
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		b.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	return dsn
}
