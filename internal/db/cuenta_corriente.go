package db

import (
	"context"

	"sycronizafhir/internal/supabase"
)

// SummarizeCuentaCorriente: resumen por cliente de la cuenta corriente del ERP
// (cantidad de movimientos, último dia_movi, último saldo y sumas).
func (db *LocalPG) SummarizeCuentaCorriente(ctx context.Context, schemaName, tableName string) (map[string]supabase.CCClientSummary, error) {
	query, err := supabase.CCSummarySQL(schemaName, tableName)
	if err != nil {
		return nil, err
	}
	rows, err := db.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return supabase.ScanCCSummaries(rows)
}

// LoadRowsWhereEquals carga todas las filas con column = value (p. ej. un cliente).
func (db *LocalPG) LoadRowsWhereEquals(
	ctx context.Context,
	schemaName, tableName, column string,
	value interface{},
	orderBy []string,
) ([]map[string]interface{}, error) {
	query, err := supabase.RowsWhereEqualsSQL(schemaName, tableName, column, orderBy)
	if err != nil {
		return nil, err
	}
	rows, err := db.pool.Query(ctx, query, value)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRowsToMaps(rows)
}
