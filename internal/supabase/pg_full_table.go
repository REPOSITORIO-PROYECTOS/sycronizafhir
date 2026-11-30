package supabase

import (
	"context"
	"fmt"
	"strings"
)

// LoadAllRows lee la tabla completa ordenada por las columnas indicadas.
// Pensado para tablas chicas (p. ej. `pendientes`, ~2-3 mil filas) que se
// reconcilian completas contra el ERP.
func (c *PGClient) LoadAllRows(ctx context.Context, schemaName, tableName string, orderBy []string) ([]map[string]interface{}, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return nil, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	query := fmt.Sprintf(`SELECT * FROM %s.%s`, quoteIdentifier(schemaName), quoteIdentifier(tableName))
	if len(orderBy) > 0 {
		parts := make([]string, 0, len(orderBy))
		for _, column := range orderBy {
			if !safeIdentifierRegex.MatchString(column) {
				return nil, fmt.Errorf("invalid order column %s", column)
			}
			parts = append(parts, quoteIdentifier(column))
		}
		query += " ORDER BY " + strings.Join(parts, ", ")
	}
	rows, err := c.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}

// DeleteRowsByPrimaryKeys borra filas por PK en una sola transacción y devuelve
// cuántas se borraron. Si una falla, no se borra ninguna.
func (c *PGClient) DeleteRowsByPrimaryKeys(
	ctx context.Context,
	schemaName, tableName string,
	pkColumns []string,
	pkRows []map[string]interface{},
) (int64, error) {
	if len(pkRows) == 0 {
		return 0, nil
	}
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return 0, fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	if len(pkColumns) == 0 {
		return 0, fmt.Errorf("primary key columns required for %s.%s", schemaName, tableName)
	}
	whereParts := make([]string, 0, len(pkColumns))
	for index, column := range pkColumns {
		if !safeIdentifierRegex.MatchString(column) {
			return 0, fmt.Errorf("invalid pk column %s", column)
		}
		whereParts = append(whereParts, fmt.Sprintf("%s = $%d", quoteIdentifier(column), index+1))
	}
	query := fmt.Sprintf(
		`DELETE FROM %s.%s WHERE %s`,
		quoteIdentifier(schemaName),
		quoteIdentifier(tableName),
		strings.Join(whereParts, " AND "),
	)

	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var deleted int64
	for _, pkRow := range pkRows {
		values := make([]interface{}, 0, len(pkColumns))
		for _, column := range pkColumns {
			value, ok := pkRow[column]
			if !ok || value == nil {
				return 0, fmt.Errorf("missing pk %s", column)
			}
			values = append(values, NormalizeParamValue(value))
		}
		tag, execErr := tx.Exec(ctx, query, values...)
		if execErr != nil {
			return 0, execErr
		}
		deleted += tag.RowsAffected()
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return deleted, nil
}
