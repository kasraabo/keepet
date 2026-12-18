package app

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	adminQueryMaxLength = 16 * 1024
	adminQueryMaxRows   = 1000
	adminQueryTimeout   = 5 * time.Second
)

var (
	adminQueryStart = regexp.MustCompile(`(?i)^(SELECT|WITH)\s+`)

	adminQueryUserExpression = regexp.MustCompile(
		`(?i)\b(FROM|JOIN)\s+user\b`,
	)

	adminQueryForbidden = regexp.MustCompile(
		`(?i)\b(INSERT|UPDATE|DELETE|MERGE|CREATE|ALTER|DROP|TRUNCATE|GRANT|REVOKE|COPY|CALL|DO|EXECUTE|PREPARE|DEALLOCATE|VACUUM|ANALYZE|REFRESH|REINDEX|CLUSTER|COMMENT|LOCK|INTO|SET|RESET|COMMIT|ROLLBACK|BEGIN|SAVEPOINT|RELEASE)\b`,
	)

	adminQueryUnsafeFunction = regexp.MustCompile(
		`(?i)\b(pg_sleep|nextval|setval|pg_advisory_lock|pg_advisory_xact_lock|lo_import|lo_export)\s*\(`,
	)

	adminQueryLocking = regexp.MustCompile(
		`(?i)\bFOR\s+(UPDATE|SHARE)\b`,
	)
)

func isAdminSelectQuery(query string) bool {
	return adminQueryStart.MatchString(strings.TrimSpace(query))
}

func validateAdminQuery(query string) error {
	query = strings.TrimSpace(query)

	if query == "" {
		return fmt.Errorf("Please enter a SQL query.")
	}

	if len(query) > adminQueryMaxLength {
		return fmt.Errorf("Query is too long. Maximum size is 16 KB.")
	}

	query = strings.TrimSpace(strings.TrimSuffix(query, ";"))

	if strings.Contains(query, ";") {
		return fmt.Errorf("Only one SQL statement is allowed.")
	}

	if strings.Contains(query, "--") ||
		strings.Contains(query, "/*") ||
		strings.Contains(query, "*/") {
		return fmt.Errorf("SQL comments are not allowed.")
	}

	if adminQueryForbidden.MatchString(query) {
		return fmt.Errorf("The query contains a forbidden SQL operation.")
	}

	if adminQueryUnsafeFunction.MatchString(query) {
		return fmt.Errorf("The query contains a restricted database function.")
	}

	if adminQueryLocking.MatchString(query) {
		return fmt.Errorf("Locking queries are not allowed.")
	}

	return nil
}

func formatAdminQueryError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Query timed out. Please simplify your query and try again."
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "Query execution failed. Please check the query and database connection."
	}

	switch pgErr.Code {
	case "42601":
		return "SQL syntax error: " + pgErr.Message

	case "42P01":
		return "Table or view not found: " + pgErr.Message

	case "42703":
		return "Column not found: " + pgErr.Message

	case "42501":
		return "Database permission error: " + pgErr.Message

	case "57014":
		return "Query canceled or timed out: " + pgErr.Message

	case "42883":
		return "SQL function error: " + pgErr.Message

	case "22003":
		return "Numeric value out of range: " + pgErr.Message

	default:
		return fmt.Sprintf(
			"Database error (%s): %s",
			pgErr.Code,
			pgErr.Message,
		)
	}
}

func (a *App) runAdminQuery(ctx context.Context, query string) (*AdminQueryResult, error) {
	if err := validateAdminQuery(query); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, adminQueryTimeout)
	defer cancel()

	tx, err := a.DB.BeginTx(ctx, pgx.TxOptions{
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		log.Printf("admin query: could not begin read-only transaction: %v", err)
		return nil, fmt.Errorf("Unable to start the query.")
	}
	defer tx.Rollback(context.Background())

	// Allow PostgreSQL to report syntax errors for malformed queries
	// that don't start with SELECT or WITH.
	// EXPLAIN parses and plans the statement without executing it.
	if !isAdminSelectQuery(query) {
		_, err := tx.Exec(ctx, "EXPLAIN "+query)
		if err != nil {
			log.Printf("admin query syntax check failed: %v", err)
			return nil, fmt.Errorf("%s", formatAdminQueryError(err))
		}

		return nil, fmt.Errorf("Only SELECT queries are allowed.")
	}

	rows, err := tx.Query(ctx, query)
	if err != nil {
		log.Printf("admin query execution failed: %v", err)
		return nil, fmt.Errorf("%s", formatAdminQueryError(err))
	}
	defer rows.Close()

	result := &AdminQueryResult{}

	for _, field := range rows.FieldDescriptions() {
		result.Columns = append(result.Columns, AdminQueryColumn{
			Name: field.Name,
		})
	}

	for rows.Next() {
		if result.Count >= adminQueryMaxRows {
			break
		}

		values, err := rows.Values()
		if err != nil {
			log.Printf("admin query: reading row failed: %v", err)
			return nil, fmt.Errorf("Unable to read query results.")
		}

		record := make([]string, len(values))
		for i, value := range values {
			if value == nil {
				record[i] = "NULL"
			} else if data, ok := value.([]byte); ok {
				record[i] = string(data)
			} else {
				record[i] = fmt.Sprint(value)
			}
		}

		result.Rows = append(result.Rows, record)
		result.Count++
	}

	if err := rows.Err(); err != nil {
		log.Printf("admin query: rows error: %v", err)
		return nil, fmt.Errorf("%s", formatAdminQueryError(err))
	}

	// Detect PostgreSQL interpreting unquoted USER as the current
	// database user instead of a table name.
	if adminQueryUserExpression.MatchString(query) &&
		len(result.Columns) == 1 &&
		strings.EqualFold(result.Columns[0].Name, "user") &&
		result.Count == 1 &&
		len(result.Rows[0]) == 1 {

		return nil, fmt.Errorf(
			"Possible SQL identifier issue:\n\n" +
				`"USER" was interpreted as a PostgreSQL keyword or expression,` + "\n" +
				"not as a table name.\n\n" +
				"If you intended to query a table named user, try:\n\n" +
				`SELECT * FROM "user" LIMIT 5;`,
		)
	}

	return result, nil
}

func (a *App) adminQueryPage(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r, "admin") {
		return
	}

	p := a.page(r, "Admin SQL Query")
	p.Business = &BusinessPage{}
	a.render(w, r, "management-query", p)
}

func (a *App) adminQueryRun(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r, "admin") {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, adminQueryMaxLength+1024)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission.", http.StatusBadRequest)
		return
	}

	query := strings.TrimSpace(r.FormValue("query"))
	p := a.page(r, "Admin SQL Query")
	p.Business = &BusinessPage{
		Query: query,
	}

	result, err := a.runAdminQuery(r.Context(), query)
	if err != nil {
		p.Business.QueryResult = &AdminQueryResult{
			Error: err.Error(),
		}
	} else {
		p.Business.QueryResult = result
	}

	a.render(w, r, "management-query", p)
}

func (a *App) adminQueryCSV(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r, "admin") {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, adminQueryMaxLength+1024)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form submission.", http.StatusBadRequest)
		return
	}

	query := strings.TrimSpace(r.FormValue("query"))
	result, err := a.runAdminQuery(r.Context(), query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="keepet-query-results.csv"`)
	w.Write([]byte("\xef\xbb\xbf"))

	writer := csv.NewWriter(w)

	headers := make([]string, len(result.Columns))
	for i, column := range result.Columns {
		headers[i] = csvSafe(column.Name)
	}
	if err := writer.Write(headers); err != nil {
		return
	}

	for _, row := range result.Rows {
		safeRow := make([]string, len(row))
		for i, value := range row {
			safeRow[i] = csvSafe(value)
		}
		if err := writer.Write(safeRow); err != nil {
			return
		}
	}

	writer.Flush()
}
