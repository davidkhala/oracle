package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	go_ora "github.com/sijms/go-ora/v2"
)

type tableCandidate struct {
	Owner       string
	TableName   string
	ColumnCount int64
	TotalWidth  int64
	EstRows     int64
	AvgRowLen   int64
}

func buildDSN(getenv func(string) string) (string, error) {
	if dsn := strings.TrimSpace(getenv("ORACLE_DSN")); dsn != "" {
		return dsn, nil
	}

	user := strings.TrimSpace(getenv("ORACLE_USER"))
	password := getenv("ORACLE_PASSWORD")
	host := strings.TrimSpace(getenv("ORACLE_HOST"))
	if host == "" {
		host = "localhost"
	}

	portStr := strings.TrimSpace(getenv("ORACLE_PORT"))
	if portStr == "" {
		portStr = "1521"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid ORACLE_PORT %q: must be an integer between 1 and 65535", portStr)
	}

	service := strings.TrimSpace(getenv("ORACLE_SERVICE"))
	if service == "" {
		service = strings.TrimSpace(getenv("ORACLE_SERVICE_NAME"))
	}
	sid := strings.TrimSpace(getenv("ORACLE_SID"))

	var missing []string
	if user == "" {
		missing = append(missing, "ORACLE_USER")
	}
	if password == "" {
		missing = append(missing, "ORACLE_PASSWORD")
	}
	if service == "" && sid == "" {
		missing = append(missing, "ORACLE_SERVICE (or ORACLE_SID)")
	}
	if len(missing) > 0 {
		return "", fmt.Errorf("missing required environment variables: %s (or set ORACLE_DSN)", strings.Join(missing, ", "))
	}

	urlOptions := map[string]string{}
	if service == "" && sid != "" {
		urlOptions["SID"] = sid
	}
	if ssl := strings.TrimSpace(getenv("ORACLE_SSL")); ssl != "" {
		urlOptions["SSL"] = ssl
	}
	if sslVerify := strings.TrimSpace(getenv("ORACLE_SSL_VERIFY")); sslVerify != "" {
		urlOptions["SSL VERIFY"] = sslVerify
	}
	if wallet := strings.TrimSpace(getenv("ORACLE_WALLET")); wallet != "" {
		urlOptions["WALLET"] = wallet
	}
	if walletPass := getenv("ORACLE_WALLET_PASSWORD"); walletPass != "" {
		urlOptions["WALLET PASSWORD"] = walletPass
	}
	if len(urlOptions) == 0 {
		urlOptions = nil
	}

	return go_ora.BuildUrl(host, port, service, user, password, urlOptions), nil
}

func quoteOracleIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func formatTableRef(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("ORACLE_TABLE cannot be empty")
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid ORACLE_TABLE %q: expected TABLE or OWNER.TABLE", raw)
	}

	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			return "", fmt.Errorf("invalid ORACLE_TABLE %q: empty identifier", raw)
		}
		if strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) && len(p) >= 2 {
			inner := strings.ReplaceAll(p[1:len(p)-1], `""`, `"`)
			if inner == "" {
				return "", fmt.Errorf("invalid ORACLE_TABLE %q: empty quoted identifier", raw)
			}
			quoted = append(quoted, quoteOracleIdent(inner))
			continue
		}
		for _, r := range p {
			if unicode.IsSpace(r) {
				return "", fmt.Errorf("invalid ORACLE_TABLE %q: unquoted identifier cannot contain whitespace", raw)
			}
		}
		for _, bad := range []string{";", `'`, `"`, "--", "/*", "*/"} {
			if strings.Contains(p, bad) {
				return "", fmt.Errorf("invalid ORACLE_TABLE %q: disallowed token %q", raw, bad)
			}
		}
		quoted = append(quoted, quoteOracleIdent(strings.ToUpper(p)))
	}
	return strings.Join(quoted, "."), nil
}

func parsePositiveIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a positive integer", key, raw)
	}
	return v, nil
}

func parseNonNegativeIntEnv(getenv func(string) string, key string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative integer", key, raw)
	}
	return v, nil
}

func parseDurationEnv(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be a non-negative duration (e.g. 0, 30s, 1m)", key, raw)
	}
	return d, nil
}

func queryWidestCandidates(ctx context.Context, db *sql.DB, nonEmptyOnly bool) ([]tableCandidate, error) {
	numRowsFilter := ""
	if nonEmptyOnly {
		numRowsFilter = "\n          AND NVL(t.num_rows, 0) > 0"
	}

	query := fmt.Sprintf(`
WITH readable_tables AS (
    SELECT /*+ MATERIALIZE */ owner, table_name, NVL(num_rows, 0) AS num_rows, NVL(avg_row_len, 0) AS avg_row_len
    FROM (
        SELECT t.owner, t.table_name, t.num_rows, t.avg_row_len
        FROM all_tables t
        JOIN all_users u ON u.username = t.owner
        WHERE t.temporary = 'N'
          AND t.secondary = 'N'
          AND t.nested = 'NO'
          AND t.external = 'NO'
          AND (u.oracle_maintained = 'N' OR t.owner = USER)%s
        UNION
        SELECT t.owner, t.table_name, t.num_rows, t.avg_row_len
        FROM all_tables t
        JOIN all_tab_privs p
          ON p.table_schema = t.owner
         AND p.table_name = t.table_name
         AND p.privilege IN ('SELECT', 'READ')
        WHERE t.temporary = 'N'
          AND t.secondary = 'N'
          AND t.nested = 'NO'
          AND t.external = 'NO'%s
    )
)
SELECT r.owner, r.table_name, COUNT(*) AS col_cnt, SUM(NVL(c.data_length, 0)) AS total_width,
       r.num_rows, r.avg_row_len
FROM readable_tables r
JOIN all_tab_columns c ON c.owner = r.owner AND c.table_name = r.table_name
GROUP BY r.owner, r.table_name, r.num_rows, r.avg_row_len
ORDER BY total_width DESC, col_cnt DESC, r.num_rows DESC
FETCH FIRST 50 ROWS ONLY`, numRowsFilter, numRowsFilter)

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []tableCandidate
	for rows.Next() {
		var c tableCandidate
		if err := rows.Scan(&c.Owner, &c.TableName, &c.ColumnCount, &c.TotalWidth, &c.EstRows, &c.AvgRowLen); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func probeTableReadable(ctx context.Context, db *sql.DB, tableRef string) (int, bool, error) {
	query := fmt.Sprintf("SELECT * FROM %s FETCH FIRST 1 ROWS ONLY", tableRef)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return 0, false, err
	}
	if len(cols) == 0 {
		return 0, false, errors.New("table returned 0 columns")
	}

	var hasRow bool
	if rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return len(cols), false, err
		}
		hasRow = true
	}
	if err := rows.Err(); err != nil {
		return len(cols), hasRow, err
	}
	return len(cols), hasRow, nil
}

func discoverWidestReadableTable(ctx context.Context, db *sql.DB) (tableCandidate, int, error) {
	seen := make(map[string]struct{})
	var emptyFallback *tableCandidate
	var emptyFallbackCols int

	for _, nonEmptyOnly := range []bool{true, false} {
		candidates, err := queryWidestCandidates(ctx, db, nonEmptyOnly)
		if err != nil {
			return tableCandidate{}, 0, fmt.Errorf("failed to query table metadata: %w", err)
		}
		for _, cand := range candidates {
			key := cand.Owner + "." + cand.TableName
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}

			tableRef := quoteOracleIdent(cand.Owner) + "." + quoteOracleIdent(cand.TableName)
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			colCount, hasRow, err := probeTableReadable(probeCtx, db, tableRef)
			cancel()
			if err != nil {
				continue
			}
			if hasRow {
				return cand, colCount, nil
			}
			if emptyFallback == nil {
				c := cand
				emptyFallback = &c
				emptyFallbackCols = colCount
			}
		}
	}

	if emptyFallback != nil {
		return *emptyFallback, emptyFallbackCols, nil
	}
	return tableCandidate{}, 0, errors.New("no readable table found in database")
}

func main() {
	log.SetFlags(0)

	dsn, err := buildDSN(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	concurrency, err := parsePositiveIntEnv(os.Getenv, "ORACLE_CONCURRENCY", 16)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	duration, err := parseDurationEnv(os.Getenv, "ORACLE_DURATION", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	fetchRows, err := parseNonNegativeIntEnv(os.Getenv, "ORACLE_FETCH_ROWS", 0)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	db, err := sql.Open("oracle", dsn)
	if err != nil {
		log.Fatalf("failed to open oracle connection: %v", err)
	}
	defer db.Close()

	db.SetMaxOpenConns(concurrency)
	db.SetMaxIdleConns(concurrency)
	db.SetConnMaxLifetime(5 * time.Minute)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = db.PingContext(pingCtx)
	pingCancel()
	if err != nil {
		log.Fatalf("failed to ping oracle database: %v", err)
	}

	durationLabel := "unlimited"
	if duration > 0 {
		durationLabel = duration.String()
	}
	fetchRowsLabel := "unlimited"
	if fetchRows > 0 {
		fetchRowsLabel = strconv.Itoa(fetchRows)
	}

	discoverCtx, discoverCancel := context.WithTimeout(context.Background(), 45*time.Second)
	rawTable := strings.TrimSpace(os.Getenv("ORACLE_TABLE"))
	var tableRef string
	if rawTable != "" {
		tableRef, err = formatTableRef(rawTable)
		if err != nil {
			discoverCancel()
			log.Fatalf("configuration error: %v", err)
		}
		colCount, _, err := probeTableReadable(discoverCtx, db, tableRef)
		discoverCancel()
		if err != nil {
			log.Fatalf("failed to probe table %s: %v", tableRef, err)
		}
		fmt.Printf("target table (from ORACLE_TABLE): %s | columns=%d | fetch_rows=%s | concurrency=%d | duration=%s\n",
			tableRef, colCount, fetchRowsLabel, concurrency, durationLabel)
	} else {
		cand, colCount, err := discoverWidestReadableTable(discoverCtx, db)
		discoverCancel()
		if err != nil {
			log.Fatalf("auto-discovery error: %v", err)
		}
		tableRef = quoteOracleIdent(cand.Owner) + "." + quoteOracleIdent(cand.TableName)
		fmt.Printf("target table (auto-discovered widest): %s | columns=%d | total_width=%d | est_rows=%d | avg_row_len=%d | fetch_rows=%s | concurrency=%d | duration=%s\n",
			tableRef, colCount, cand.TotalWidth, cand.EstRows, cand.AvgRowLen, fetchRowsLabel, concurrency, durationLabel)
	}

	query := fmt.Sprintf("SELECT * FROM %s", tableRef)
	if fetchRows > 0 {
		query = fmt.Sprintf("SELECT * FROM %s FETCH FIRST %d ROWS ONLY", tableRef, fetchRows)
	}
	fmt.Printf("query: %s\n", query)

	var totalRows atomic.Uint64
	var totalQueries atomic.Uint64
	var totalErrors atomic.Uint64
	var firstErrOnce sync.Once

	recordError := func(stage string, err error) {
		if err == nil {
			return
		}
		totalErrors.Add(1)
		firstErrOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "first %s error: %v\n", stage, err)
		})
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var ctx context.Context
	var cancel context.CancelFunc
	if duration > 0 {
		ctx, cancel = context.WithTimeout(sigCtx, duration)
	} else {
		ctx, cancel = context.WithCancel(sigCtx)
	}
	defer cancel()

	startTime := time.Now()

	var statsWG sync.WaitGroup
	statsWG.Add(1)
	// 每秒统计一次 Rows/s 和 QPS
	go func() {
		defer statsWG.Done()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		var prevRows, prevQueries, prevErrors uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				curRows := totalRows.Load()
				curQueries := totalQueries.Load()
				curErrors := totalErrors.Load()
				fmt.Printf("time=%s | rows/s=%d | qps=%d | err/s=%d | total_rows=%d | total_errors=%d\n",
					time.Now().Format("15:04:05"),
					curRows-prevRows,
					curQueries-prevQueries,
					curErrors-prevErrors,
					curRows,
					curErrors,
				)
				prevRows = curRows
				prevQueries = curQueries
				prevErrors = curErrors
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var vals []any
			var ptrs []any

			for {
				if ctx.Err() != nil {
					return
				}

				rows, err := db.QueryContext(ctx, query)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					recordError("query", err)
					continue
				}

				cols, err := rows.Columns()
				if err != nil {
					_ = rows.Close()
					if ctx.Err() != nil {
						return
					}
					recordError("columns", err)
					continue
				}
				if len(vals) != len(cols) {
					vals = make([]any, len(cols))
					ptrs = make([]any, len(cols))
					for j := range vals {
						ptrs[j] = &vals[j]
					}
				}

				for rows.Next() {
					if ctx.Err() != nil {
						break
					}
					if err := rows.Scan(ptrs...); err != nil {
						recordError("scan", err)
						continue
					}
					totalRows.Add(1)
				}
				if err := rows.Err(); err != nil && ctx.Err() == nil {
					recordError("rows", err)
				}
				_ = rows.Close()

				if ctx.Err() == nil {
					totalQueries.Add(1)
				}
			}
		}()
	}

	wg.Wait()
	cancel()
	statsWG.Wait()

	elapsed := time.Since(startTime).Seconds()
	finalRows := totalRows.Load()
	finalQueries := totalQueries.Load()
	finalErrors := totalErrors.Load()
	var avgRowsPerSec, avgQPS float64
	if elapsed > 0 {
		avgRowsPerSec = float64(finalRows) / elapsed
		avgQPS = float64(finalQueries) / elapsed
	}
	fmt.Printf("summary | elapsed=%.2fs | total_rows=%d | total_queries=%d | total_errors=%d | avg_rows/s=%.2f | avg_qps=%.2f\n",
		elapsed, finalRows, finalQueries, finalErrors, avgRowsPerSec, avgQPS,
	)
}
