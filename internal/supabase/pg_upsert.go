package supabase

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PGClient struct {
	pool      *pgxpool.Pool
	tableMeta sync.Map
}

type cachedTableMeta struct {
	allowedColumns  map[string]bool
	requiredColumns []requiredInsertColumn
}

var safeIdentifierRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

type requiredInsertColumn struct {
	Name     string
	DataType string
}

// PoolConfigFromDSN parses a DSN for use with Supabase Postgres (incl. pooler en modo transacción),
// evitando prepared statements persistentes que provocan SQLSTATE 42P05.
func PoolConfigFromDSN(dsn string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.ConnConfig.StatementCacheCapacity = 0
	cfg.ConnConfig.DescriptionCacheCapacity = 0
	return cfg, nil
}

func NewPGClient(ctx context.Context, dsn string) (*PGClient, error) {
	cfg, err := PoolConfigFromDSN(dsn)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}

	if err = pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}

	return &PGClient{pool: pool}, nil
}

func (c *PGClient) Close() {
	c.pool.Close()
}

func (c *PGClient) Ping(ctx context.Context) error {
	return c.pool.Ping(ctx)
}

func (c *PGClient) TableExists(ctx context.Context, schemaName, tableName string) (bool, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return false, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	var exists bool
	err := c.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.tables
			WHERE table_schema = $1
			  AND table_name = $2
			  AND table_type = 'BASE TABLE'
		)`, schemaName, tableName).Scan(&exists)
	return exists, err
}

func (c *PGClient) CountTableRows(ctx context.Context, schemaName, tableName string) (int64, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return 0, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	query := fmt.Sprintf(`SELECT COUNT(*) FROM %s.%s`, quoteIdentifier(schemaName), quoteIdentifier(tableName))
	var total int64
	if err := c.pool.QueryRow(ctx, query).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func (c *PGClient) ReadTableColumns(ctx context.Context, schemaName, tableName string) (map[string]bool, error) {
	return c.readTableColumns(ctx, schemaName, tableName)
}

func (c *PGClient) LoadPrimaryKeyRows(ctx context.Context, schemaName, tableName string, pkColumns []string) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return nil, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	if len(pkColumns) == 0 {
		return nil, fmt.Errorf("primary key columns required for %s.%s", schemaName, tableName)
	}
	for _, column := range pkColumns {
		if !safeIdentifierRegex.MatchString(column) {
			return nil, fmt.Errorf("invalid pk column %s", column)
		}
	}

	selectParts := make([]string, 0, len(pkColumns))
	for _, column := range pkColumns {
		selectParts = append(selectParts, quoteIdentifier(column))
	}

	query := fmt.Sprintf(
		`SELECT %s FROM %s.%s ORDER BY %s ASC`,
		strings.Join(selectParts, ", "),
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		strings.Join(selectParts, ", "),
	)
	rows, err := c.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanRemoteRows(rows)
}

func (c *PGClient) LoadRowsByPrimaryKeys(
	ctx context.Context,
	schemaName, tableName string,
	pkColumns []string,
	pkRows []map[string]interface{},
) ([]map[string]interface{}, error) {
	if len(pkRows) == 0 {
		return []map[string]interface{}{}, nil
	}
	if len(pkColumns) == 1 {
		return c.loadRowsBySinglePrimaryKey(ctx, schemaName, tableName, pkColumns[0], pkRows)
	}
	return c.loadRowsByCompositePrimaryKeys(ctx, schemaName, tableName, pkColumns, pkRows)
}

func (c *PGClient) loadRowsBySinglePrimaryKey(
	ctx context.Context,
	schemaName, tableName, pkColumn string,
	pkRows []map[string]interface{},
) ([]map[string]interface{}, error) {
	values := make([]interface{}, 0, len(pkRows))
	for _, row := range pkRows {
		values = append(values, row[pkColumn])
	}

	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE %s = ANY($1)`,
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		quoteIdentifier(pkColumn),
	)
	// #region agent log
	agentDebugLog("pg_upsert.go:loadRowsBySinglePrimaryKey", "ANY($1) query params", "E", map[string]interface{}{
		"table":   tableName,
		"pkColumn": pkColumn,
		"valuesType": fmt.Sprintf("%T", values),
		"valuesLen": len(values),
	})
	// #endregion
	rows, err := c.pool.Query(ctx, query, normalizeParamValue(values))
	if err != nil {
		// #region agent log
		agentDebugLog("pg_upsert.go:loadRowsBySinglePrimaryKey", "ANY($1) query failed", "E", map[string]interface{}{
			"table": tableName,
			"error": err.Error(),
		})
		// #endregion
		return nil, err
	}
	defer rows.Close()

	return scanRemoteRows(rows)
}

func (c *PGClient) loadRowsByCompositePrimaryKeys(
	ctx context.Context,
	schemaName, tableName string,
	pkColumns []string,
	pkRows []map[string]interface{},
) ([]map[string]interface{}, error) {
	result := make([]map[string]interface{}, 0, len(pkRows))
	for _, pkRow := range pkRows {
		whereParts := make([]string, 0, len(pkColumns))
		values := make([]interface{}, 0, len(pkColumns))
		for index, column := range pkColumns {
			whereParts = append(whereParts, fmt.Sprintf("%s = $%d", quoteIdentifier(column), index+1))
			values = append(values, pkRow[column])
		}
		query := fmt.Sprintf(
			`SELECT * FROM %s.%s WHERE %s LIMIT 1`,
			quoteIdentifier(schemaName),
			quoteIdentifier(tableName),
			strings.Join(whereParts, " AND "),
		)
		rows, err := c.pool.Query(ctx, query, values...)
		if err != nil {
			return nil, err
		}
		chunk, scanErr := scanRemoteRows(rows)
		rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, chunk...)
	}
	return result, nil
}

func scanRemoteRows(rows pgx.Rows) ([]map[string]interface{}, error) {
	fieldDescriptions := rows.FieldDescriptions()
	result := make([]map[string]interface{}, 0)
	for rows.Next() {
		values, valuesErr := rows.Values()
		if valuesErr != nil {
			return nil, valuesErr
		}
		item := make(map[string]interface{}, len(values))
		for index, field := range fieldDescriptions {
			item[string(field.Name)] = values[index]
		}
		result = append(result, NormalizeRowMap(item))
	}
	return result, rows.Err()
}

func (c *PGClient) UpsertRows(ctx context.Context, schemaName, tableName string, rows []map[string]interface{}, conflictColumns []string) error {
	if len(rows) == 0 {
		return nil
	}
	for index := range rows {
		rows[index] = NormalizeRowMap(rows[index])
	}
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return fmt.Errorf("invalid target identifier %s.%s", schemaName, tableName)
	}
	if len(conflictColumns) == 0 {
		return fmt.Errorf("conflict columns are required for table %s", tableName)
	}

	columnSet := make(map[string]bool)
	for _, row := range rows {
		for key := range row {
			if !safeIdentifierRegex.MatchString(key) {
				return fmt.Errorf("invalid column name %s", key)
			}
			columnSet[key] = true
		}
	}
	columnNames := make([]string, 0, len(columnSet))
	for key := range columnSet {
		columnNames = append(columnNames, key)
	}
	sort.Strings(columnNames)

	allowedColumns, err := c.readTableColumns(ctx, schemaName, tableName)
	if err != nil {
		return err
	}
	columnNames = filterAllowedColumns(columnNames, allowedColumns)
	if len(columnNames) == 0 {
		return fmt.Errorf("no compatible columns for target table %s.%s", schemaName, tableName)
	}

	requiredColumns, err := c.readRequiredInsertColumns(ctx, schemaName, tableName)
	if err != nil {
		return err
	}
	fillMissingRequired := true

	filteredConflicts := filterAllowedColumns(conflictColumns, allowedColumns)
	if len(filteredConflicts) == 0 {
		if remotePK, pkErr := c.readPrimaryKeys(ctx, schemaName, tableName); pkErr == nil && len(remotePK) > 0 {
			filteredConflicts = filterAllowedColumns(remotePK, allowedColumns)
		}
	}
	if len(filteredConflicts) == 0 {
		if uniqueConstraints, uniqErr := c.readUniqueConstraints(ctx, schemaName, tableName); uniqErr == nil && len(uniqueConstraints) > 0 {
			best := pickBestConflict(uniqueConstraints, columnNames, allowedColumns)
			if len(best) > 0 {
				filteredConflicts = best
			}
		}
	}
	if len(filteredConflicts) == 0 {
		return fmt.Errorf("no compatible conflict columns for target table %s.%s", schemaName, tableName)
	}

	prepared := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		if len(filteredConflicts) == 1 &&
			filteredConflicts[0] == "id" &&
			allowedColumns["id"] &&
			len(conflictColumns) == 1 {
			if _, hasID := row["id"]; !hasID {
				if v, ok := row[conflictColumns[0]]; ok {
					row["id"] = v
				}
			}
		}

		for _, name := range filteredConflicts {
			if _, ok := row[name]; !ok {
				return fmt.Errorf("conflict column %s missing in payload for %s.%s", name, schemaName, tableName)
			}
		}

		missingRequired := false
		for _, required := range requiredColumns {
			if _, ok := row[required.Name]; !ok || row[required.Name] == nil {
				missingRequired = true
				break
			}
		}

		if missingRequired {
			if fillMissingRequired {
				for _, required := range requiredColumns {
					if _, ok := row[required.Name]; ok && row[required.Name] != nil {
						continue
					}
					row[required.Name] = mockValueForRequired(required, row, filteredConflicts)
				}
			} else {
				rowColumns := filterRowColumns(row, allowedColumns)
				if len(rowColumns) == 0 {
					continue
				}
				updated, updateErr := c.updateExistingRow(ctx, schemaName, tableName, rowColumns, filteredConflicts, row)
				if updateErr != nil {
					return updateErr
				}
				if !updated {
					return fmt.Errorf("row missing required columns for insert into %s.%s and does not exist for update", schemaName, tableName)
				}
				continue
			}
		}

		prepared = append(prepared, row)
	}

	if len(prepared) == 0 {
		return nil
	}

	return c.upsertMultiRow(ctx, schemaName, tableName, columnNames, filteredConflicts, prepared)
}

func filterRowColumns(row map[string]interface{}, allowedColumns map[string]bool) []string {
	rowColumns := make([]string, 0, len(row))
	for key := range row {
		if allowedColumns[key] && row[key] != nil {
			rowColumns = append(rowColumns, key)
		}
	}
	sort.Strings(rowColumns)
	return rowColumns
}

const upsertSubBatchSize = 75

func (c *PGClient) upsertMultiRow(ctx context.Context, schemaName, tableName string, columnNames, conflictColumns []string, rows []map[string]interface{}) error {
	for start := 0; start < len(rows); start += upsertSubBatchSize {
		end := start + upsertSubBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		if err := c.upsertMultiRowBatch(ctx, schemaName, tableName, columnNames, conflictColumns, rows[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (c *PGClient) upsertMultiRowBatch(ctx context.Context, schemaName, tableName string, columnNames, conflictColumns []string, rows []map[string]interface{}) error {
	if len(rows) == 0 {
		return nil
	}

	quotedColumns := make([]string, 0, len(columnNames))
	for _, name := range columnNames {
		quotedColumns = append(quotedColumns, quoteIdentifier(name))
	}

	conflictQuoted := make([]string, 0, len(conflictColumns))
	conflictSet := map[string]bool{}
	for _, name := range conflictColumns {
		conflictQuoted = append(conflictQuoted, quoteIdentifier(name))
		conflictSet[name] = true
	}

	updates := make([]string, 0, len(columnNames))
	for _, name := range columnNames {
		if conflictSet[name] {
			continue
		}
		quoted := quoteIdentifier(name)
		updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", quoted, quoted))
	}

	var conflictClause string
	if len(updates) == 0 {
		conflictClause = "DO NOTHING"
	} else {
		conflictClause = "DO UPDATE SET " + strings.Join(updates, ", ")
	}

	valueGroups := make([]string, 0, len(rows))
	values := make([]interface{}, 0, len(rows)*len(columnNames))
	paramIndex := 1
	for _, row := range rows {
		placeholders := make([]string, 0, len(columnNames))
		for _, name := range columnNames {
			placeholders = append(placeholders, fmt.Sprintf("$%d", paramIndex))
			paramIndex++
			if value, ok := row[name]; ok {
				normalized := normalizeParamValue(value)
				// #region agent log
				if isSliceLike(value) {
					agentDebugLog("pg_upsert.go:upsertMultiRowBatch", "upsert slice column", "A", map[string]interface{}{
						"table":    tableName,
						"column":   name,
						"rawType":  fmt.Sprintf("%T", value),
						"normType": fmt.Sprintf("%T", normalized),
						"len":      sliceLen(value),
					})
				}
				// #endregion
				values = append(values, normalized)
			} else {
				values = append(values, nil)
			}
		}
		valueGroups = append(valueGroups, "("+strings.Join(placeholders, ", ")+")")
	}

	query := fmt.Sprintf(
		"INSERT INTO %s.%s (%s) VALUES %s ON CONFLICT (%s) %s",
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		strings.Join(quotedColumns, ", "),
		strings.Join(valueGroups, ", "),
		strings.Join(conflictQuoted, ", "),
		conflictClause,
	)

	err := c.execUpsert(ctx, tableName, query, values...)
	// #region agent log
	if err != nil {
		agentDebugLog("pg_upsert.go:upsertMultiRowBatch", "upsert exec failed", "A", map[string]interface{}{
			"table":      tableName,
			"rowCount":   len(rows),
			"columnCount": len(columnNames),
			"error":      err.Error(),
		})
	}
	// #endregion
	return err
}

func (c *PGClient) upsertSingleRow(ctx context.Context, schemaName, tableName string, columnNames, conflictColumns []string, row map[string]interface{}) error {
	quotedColumns := make([]string, 0, len(columnNames))
	valuePlaceholders := make([]string, 0, len(columnNames))
	values := make([]interface{}, 0, len(columnNames))
	for index, name := range columnNames {
		quotedColumns = append(quotedColumns, quoteIdentifier(name))
		valuePlaceholders = append(valuePlaceholders, fmt.Sprintf("$%d", index+1))
		values = append(values, normalizeParamValue(row[name]))
	}

	conflictQuoted := make([]string, 0, len(conflictColumns))
	conflictSet := map[string]bool{}
	for _, name := range conflictColumns {
		if !safeIdentifierRegex.MatchString(name) {
			return fmt.Errorf("invalid conflict column %s", name)
		}
		conflictQuoted = append(conflictQuoted, quoteIdentifier(name))
		conflictSet[name] = true
	}

	updates := make([]string, 0, len(columnNames))
	for _, name := range columnNames {
		if conflictSet[name] {
			continue
		}
		quoted := quoteIdentifier(name)
		updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", quoted, quoted))
	}

	var conflictClause string
	if len(updates) == 0 {
		conflictClause = "DO NOTHING"
	} else {
		conflictClause = "DO UPDATE SET " + strings.Join(updates, ", ")
	}

	query := fmt.Sprintf(
		"INSERT INTO %s.%s (%s) VALUES (%s) ON CONFLICT (%s) %s",
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		strings.Join(quotedColumns, ", "),
		strings.Join(valuePlaceholders, ", "),
		strings.Join(conflictQuoted, ", "),
		conflictClause,
	)

	_, err := c.pool.Exec(ctx, query, values...)
	return err
}

func quoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func (c *PGClient) readTableColumns(ctx context.Context, schemaName, tableName string) (map[string]bool, error) {
	meta, err := c.loadTableMeta(ctx, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	return meta.allowedColumns, nil
}

func (c *PGClient) readRequiredInsertColumns(ctx context.Context, schemaName, tableName string) ([]requiredInsertColumn, error) {
	meta, err := c.loadTableMeta(ctx, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	return meta.requiredColumns, nil
}

func (c *PGClient) loadTableMeta(ctx context.Context, schemaName, tableName string) (cachedTableMeta, error) {
	cacheKey := schemaName + "." + tableName
	if cached, ok := c.tableMeta.Load(cacheKey); ok {
		return cached.(cachedTableMeta), nil
	}

	allowedColumns, err := c.readTableColumnsUncached(ctx, schemaName, tableName)
	if err != nil {
		return cachedTableMeta{}, err
	}
	requiredColumns, err := c.readRequiredInsertColumnsUncached(ctx, schemaName, tableName)
	if err != nil {
		return cachedTableMeta{}, err
	}

	meta := cachedTableMeta{
		allowedColumns:  allowedColumns,
		requiredColumns: requiredColumns,
	}
	c.tableMeta.Store(cacheKey, meta)
	return meta, nil
}

func (c *PGClient) readTableColumnsUncached(ctx context.Context, schemaName, tableName string) (map[string]bool, error) {
	const query = `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = $1
		  AND table_name = $2`

	rows, err := c.pool.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := make(map[string]bool)
	for rows.Next() {
		var columnName string
		if err = rows.Scan(&columnName); err != nil {
			return nil, err
		}
		columns[columnName] = true
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("target table has no columns or does not exist: %s.%s", schemaName, tableName)
	}

	return columns, nil
}

func (c *PGClient) readPrimaryKeys(ctx context.Context, schemaName, tableName string) ([]string, error) {
	const query = `
		SELECT kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
		   AND tc.table_schema = kcu.table_schema
		   AND tc.table_name = kcu.table_name
		WHERE tc.constraint_type = 'PRIMARY KEY'
		  AND tc.table_schema = $1
		  AND tc.table_name = $2
		ORDER BY kcu.ordinal_position`

	rows, err := c.pool.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	keys := make([]string, 0)
	for rows.Next() {
		var columnName string
		if err = rows.Scan(&columnName); err != nil {
			return nil, err
		}
		keys = append(keys, columnName)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	return keys, nil
}

func (c *PGClient) readRequiredInsertColumnsUncached(ctx context.Context, schemaName, tableName string) ([]requiredInsertColumn, error) {
	const query = `
		SELECT column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = $1
		  AND table_name = $2
		  AND is_nullable = 'NO'
		  AND column_default IS NULL
		  AND is_identity = 'NO'
		ORDER BY ordinal_position`

	rows, err := c.pool.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols := make([]requiredInsertColumn, 0)
	for rows.Next() {
		var columnName string
		var dataType string
		if err = rows.Scan(&columnName, &dataType); err != nil {
			return nil, err
		}
		cols = append(cols, requiredInsertColumn{Name: columnName, DataType: dataType})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	return cols, nil
}

func (c *PGClient) readUniqueConstraints(ctx context.Context, schemaName, tableName string) ([][]string, error) {
	const query = `
		SELECT tc.constraint_name, kcu.column_name
		FROM information_schema.table_constraints tc
		JOIN information_schema.key_column_usage kcu
			ON tc.constraint_name = kcu.constraint_name
		   AND tc.table_schema = kcu.table_schema
		   AND tc.table_name = kcu.table_name
		WHERE tc.constraint_type = 'UNIQUE'
		  AND tc.table_schema = $1
		  AND tc.table_name = $2
		ORDER BY tc.constraint_name, kcu.ordinal_position`

	rows, err := c.pool.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := map[string][]string{}
	order := make([]string, 0)
	seen := map[string]bool{}
	for rows.Next() {
		var constraintName string
		var columnName string
		if err = rows.Scan(&constraintName, &columnName); err != nil {
			return nil, err
		}
		if !seen[constraintName] {
			seen[constraintName] = true
			order = append(order, constraintName)
		}
		grouped[constraintName] = append(grouped[constraintName], columnName)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	constraints := make([][]string, 0, len(order))
	for _, name := range order {
		constraints = append(constraints, grouped[name])
	}
	return constraints, nil
}

func pickBestConflict(candidates [][]string, payloadColumns []string, allowedColumns map[string]bool) []string {
	valid := make([][]string, 0)
	for _, cols := range candidates {
		filtered := filterAllowedColumns(cols, allowedColumns)
		if len(filtered) == 0 {
			continue
		}
		ok := true
		for _, col := range filtered {
			if !slices.Contains(payloadColumns, col) {
				ok = false
				break
			}
		}
		if ok {
			valid = append(valid, filtered)
		}
	}
	if len(valid) == 0 {
		return nil
	}

	sort.Slice(valid, func(i, j int) bool {
		if len(valid[i]) != len(valid[j]) {
			return len(valid[i]) < len(valid[j])
		}
		return strings.Join(valid[i], ",") < strings.Join(valid[j], ",")
	})
	return valid[0]
}

func (c *PGClient) updateExistingRow(ctx context.Context, schemaName, tableName string, rowColumns, conflictColumns []string, row map[string]interface{}) (bool, error) {
	whereParts := make([]string, 0, len(conflictColumns))
	whereValues := make([]interface{}, 0, len(conflictColumns))

	for i, name := range conflictColumns {
		if row[name] == nil {
			return false, fmt.Errorf("conflict column %s missing in payload for %s.%s", name, schemaName, tableName)
		}
		whereParts = append(whereParts, fmt.Sprintf("%s = $%d", quoteIdentifier(name), i+1))
		whereValues = append(whereValues, normalizeParamValue(row[name]))
	}

	updateColumns := make([]string, 0, len(rowColumns))
	for _, name := range rowColumns {
		if slices.Contains(conflictColumns, name) {
			continue
		}
		updateColumns = append(updateColumns, name)
	}

	if len(updateColumns) == 0 {
		query := fmt.Sprintf(
			`SELECT 1 FROM %s.%s WHERE %s LIMIT 1`,
			quoteIdentifier(schemaName),
			quoteIdentifier(tableName),
			strings.Join(whereParts, " AND "),
		)
		var one int
		err := c.pool.QueryRow(ctx, query, whereValues...).Scan(&one)
		if err == pgx.ErrNoRows {
			return false, nil
		}
		return err == nil, err
	}

	setParts := make([]string, 0, len(updateColumns))
	values := make([]interface{}, 0, len(updateColumns)+len(whereValues))
	for i, name := range updateColumns {
		setParts = append(setParts, fmt.Sprintf("%s = $%d", quoteIdentifier(name), i+1))
		values = append(values, normalizeParamValue(row[name]))
	}

	wherePartsUpdate := make([]string, 0, len(conflictColumns))
	for i, name := range conflictColumns {
		wherePartsUpdate = append(wherePartsUpdate, fmt.Sprintf("%s = $%d", quoteIdentifier(name), len(updateColumns)+i+1))
	}
	values = append(values, whereValues...)

	query := fmt.Sprintf(
		`UPDATE %s.%s SET %s WHERE %s`,
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		strings.Join(setParts, ", "),
		strings.Join(wherePartsUpdate, " AND "),
	)

	tag, err := c.pool.Exec(ctx, query, values...)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// PatchExistingColumns hace UPDATE por PK. Nunca INSERT (pedido_pagina.estado).
func (c *PGClient) PatchExistingColumns(
	ctx context.Context,
	schemaName, tableName string,
	pkColumns []string,
	row map[string]interface{},
) (bool, error) {
	if len(pkColumns) == 0 || row == nil {
		return false, nil
	}
	rowColumns := make([]string, 0, len(row))
	for name := range row {
		if safeIdentifierRegex.MatchString(name) {
			rowColumns = append(rowColumns, name)
		}
	}
	sort.Strings(rowColumns)
	return c.updateExistingRow(ctx, schemaName, tableName, rowColumns, pkColumns, row)
}

func mockValueForRequired(required requiredInsertColumn, row map[string]interface{}, conflictColumns []string) interface{} {
	name := strings.ToLower(required.Name)
	dataType := strings.ToLower(required.DataType)

	if required.Name == "id" && row["id"] == nil && len(conflictColumns) > 0 && row[conflictColumns[0]] != nil {
		return row[conflictColumns[0]]
	}

	if strings.Contains(dataType, "double") || strings.Contains(dataType, "numeric") || strings.Contains(dataType, "real") ||
		strings.Contains(dataType, "integer") || strings.Contains(dataType, "bigint") || strings.Contains(dataType, "smallint") {
		return 0
	}
	if strings.Contains(dataType, "boolean") {
		return false
	}
	if strings.Contains(name, "fecha") {
		return "1970-01-01"
	}
	if strings.Contains(name, "estado") {
		return "mock"
	}
	if strings.Contains(name, "tipo") {
		return "mock"
	}
	if strings.Contains(name, "numero") {
		return "0"
	}
	return "mock"
}

func filterAllowedColumns(columns []string, allowed map[string]bool) []string {
	filtered := make([]string, 0, len(columns))
	for _, columnName := range columns {
		if allowed[columnName] {
			filtered = append(filtered, columnName)
		}
	}
	return filtered
}

func (c *PGClient) LoadUpdatedRows(ctx context.Context, schemaName, tableName string, since time.Time) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return nil, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}

	isDateColumn, err := c.isFechaModificacionDate(ctx, schemaName, tableName)
	if err != nil {
		return nil, err
	}

	whereClause := "fecha_modificacion > $1"
	if isDateColumn {
		whereClause = "fecha_modificacion >= $1::date"
	}

	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE fecha_modificacion IS NOT NULL AND %s ORDER BY fecha_modificacion ASC`,
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		whereClause,
	)

	rows, err := c.pool.Query(ctx, query, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanRemoteRows(rows)
}

// LoadUpdatedRowsLocalClock es como LoadUpdatedRows pero para tablas cuyo
// fecha_modificacion (+ hora_modificacion) está en hora de pared de Argentina:
// convierte el checkpoint `since` (instante absoluto) a esa hora antes de
// comparar, y resta `lookback` como margen de seguridad. Aplicar dos veces la
// misma fila debe ser idempotente en quien la consume.
func (c *PGClient) LoadUpdatedRowsLocalClock(ctx context.Context, schemaName, tableName string, since time.Time, lookback time.Duration) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return nil, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	isDateColumn, err := c.isFechaModificacionDate(ctx, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	hasHora, err := c.hasColumn(ctx, schemaName, tableName, "hora_modificacion")
	if err != nil {
		return nil, err
	}
	whereClause, arg := LocalClockWhereClause(since, lookback, isDateColumn, hasHora)
	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE fecha_modificacion IS NOT NULL AND %s ORDER BY fecha_modificacion ASC`,
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		whereClause,
	)
	rows, err := c.pool.Query(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}

// LocalClockWhereClause arma el filtro y su parámetro ($1, texto) comparando en
// hora de pared de Argentina. Se pasa como texto para que Postgres no aplique
// la zona de la sesión (UTC en Supabase).
func LocalClockWhereClause(since time.Time, lookback time.Duration, isDateColumn, hasHora bool) (string, string) {
	if lookback < 0 {
		lookback = 0
	}
	local := since.Add(-lookback).In(time.FixedZone("ART", -3*60*60))
	stamp := local.Format("2006-01-02 15:04:05.999999")
	switch {
	case isDateColumn && hasHora:
		return `(fecha_modificacion::timestamp + COALESCE(hora_modificacion, TIME '00:00:00')) > $1::timestamp`, stamp
	case isDateColumn:
		return `fecha_modificacion >= $1::date`, local.Format("2006-01-02")
	default:
		return `fecha_modificacion > $1::timestamp`, stamp
	}
}

func (c *PGClient) hasColumn(ctx context.Context, schemaName, tableName, columnName string) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = $2 AND column_name = $3)`
	var exists bool
	if err := c.pool.QueryRow(ctx, query, schemaName, tableName, columnName).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func (c *PGClient) isFechaModificacionDate(ctx context.Context, schemaName, tableName string) (bool, error) {
	const query = `
		SELECT data_type
		FROM information_schema.columns
		WHERE table_schema = $1
		  AND table_name = $2
		  AND column_name = 'fecha_modificacion'
		LIMIT 1`

	var dataType string
	if err := c.pool.QueryRow(ctx, query, schemaName, tableName).Scan(&dataType); err != nil {
		return false, err
	}
	return dataType == "date", nil
}

func (c *PGClient) ResolvePedidoPaginaDetailTable(ctx context.Context, schemaName string) (string, error) {
	candidates := []string{"pedido_pagina_detail", "pedido_pagina_d", "pedido_pagina_detalle"}
	for _, name := range candidates {
		ok, err := c.TableExists(ctx, schemaName, name)
		if err != nil {
			return "", err
		}
		if ok {
			return name, nil
		}
	}
	return "", nil
}

func (c *PGClient) LoadPedidoPaginaHeadsAfterID(
	ctx context.Context,
	schemaName string,
	afterID int64,
	limit int,
) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) {
		return nil, fmt.Errorf("invalid schema name: %s", schemaName)
	}
	if limit <= 0 {
		limit = 100
	}
	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE pedido_id > $1 ORDER BY pedido_id ASC LIMIT $2`,
		quoteIdentifier(schemaName),
		quoteIdentifier("pedido_pagina"),
	)
	rows, err := c.pool.Query(ctx, query, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}

func (c *PGClient) LoadPedidoPaginaHeadsEstadoNAfterID(
	ctx context.Context,
	schemaName string,
	afterID int64,
	limit int,
) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) {
		return nil, fmt.Errorf("invalid schema name: %s", schemaName)
	}
	if limit <= 0 {
		limit = 100
	}
	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE pedido_id > $1 AND UPPER(TRIM(COALESCE(estado, ''))) = 'N' ORDER BY pedido_id ASC LIMIT $2`,
		quoteIdentifier(schemaName),
		quoteIdentifier("pedido_pagina"),
	)
	rows, err := c.pool.Query(ctx, query, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}

func (c *PGClient) LoadPedidoPaginaDetails(
	ctx context.Context,
	schemaName, detailTable string,
	pedidoID int64,
) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(detailTable) {
		return nil, fmt.Errorf("invalid table identifier")
	}
	query := fmt.Sprintf(
		`SELECT * FROM %s.%s WHERE pedido_id = $1 ORDER BY prod_id ASC`,
		quoteIdentifier(schemaName),
		quoteIdentifier(detailTable),
	)
	rows, err := c.pool.Query(ctx, query, pedidoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}
