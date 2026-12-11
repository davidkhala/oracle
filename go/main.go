package main

import (
	"context"
	"database/sql"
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

	go_ora "github.com/sijms/go-ora/v2"
)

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

func main() {
	log.SetFlags(0)

	dsn, err := buildDSN(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	db, err := sql.Open("oracle", dsn)
	if err != nil {
		log.Fatalf("failed to open oracle connection: %v", err)
	}
	defer db.Close()

	const (
		concurrency = 16
		duration    = 30 * time.Second
	)
	db.SetMaxOpenConns(concurrency)
	db.SetMaxIdleConns(concurrency)
	db.SetConnMaxLifetime(5 * time.Minute)

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = db.PingContext(pingCtx)
	pingCancel()
	if err != nil {
		log.Fatalf("failed to ping oracle database: %v", err)
	}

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

	ctx, cancel := context.WithTimeout(sigCtx, duration)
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
	query := "SELECT id, col1, col2 FROM your_table WHERE id BETWEEN :1 AND :2"

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}

				startID := workerID*10000 + 1
				endID := startID + 999
				rows, err := db.QueryContext(ctx, query, startID, endID)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					recordError("query", err)
					continue
				}

				var count uint64
				for rows.Next() {
					var id int64
					var c1, c2 sql.NullString
					if err := rows.Scan(&id, &c1, &c2); err != nil {
						recordError("scan", err)
						continue
					}
					count++
				}
				if err := rows.Err(); err != nil && ctx.Err() == nil {
					recordError("rows", err)
				}
				_ = rows.Close()

				totalRows.Add(count)
				totalQueries.Add(1)
			}
		}(i)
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
