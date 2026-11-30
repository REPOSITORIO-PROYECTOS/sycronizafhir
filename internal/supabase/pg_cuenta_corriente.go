package supabase

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"
)

// CCClientSummary resume la cuenta corriente de un cliente (ERP o Supabase)
// para decidir rápido si hay que volver a copiarla.
type CCClientSummary struct {
	ClienID    string
	Rows       int64
	MaxDiaMovi string
	LastSaldo  float64
	SumDebe    float64
	SumHaber   float64
}

// CCSummarySQL arma la consulta de resumen por cliente. Sirve igual para el
// Postgres 9.1 del ERP y para Supabase (array_agg con ORDER BY existe desde 9.0).
func CCSummarySQL(schemaName, tableName string) (string, error) {
	if !safeIdentifierRegex.MatchString(schemaName) || !safeIdentifierRegex.MatchString(tableName) {
		return "", fmt.Errorf("invalid table identifier %s.%s", schemaName, tableName)
	}
	return fmt.Sprintf(`
		SELECT clien_id::text,
		       count(*)::bigint,
		       COALESCE(max(trim(dia_movi)), ''),
		       COALESCE((array_agg(cc_saldo ORDER BY dia_movi DESC))[1], 0)::float8,
		       COALESCE(sum(cc_debe), 0)::float8,
		       COALESCE(sum(cc_haber), 0)::float8
		FROM %s.%s
		GROUP BY clien_id`, quoteIdentifier(schemaName), quoteIdentifier(tableName)), nil
}

// ScanCCSummaries lee el resultado de CCSummarySQL.
type ccSummaryRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func ScanCCSummaries(rows ccSummaryRows) (map[string]CCClientSummary, error) {
	out := make(map[string]CCClientSummary)
	for rows.Next() {
		var s CCClientSummary
		if err := rows.Scan(&s.ClienID, &s.Rows, &s.MaxDiaMovi, &s.LastSaldo, &s.SumDebe, &s.SumHaber); err != nil {
			return nil, err
		}
		s.ClienID = strings.TrimSpace(s.ClienID)
		s.MaxDiaMovi = strings.TrimSpace(s.MaxDiaMovi)
		out[s.ClienID] = s
	}
	return out, rows.Err()
}

// SummarizeCuentaCorriente devuelve el resumen por cliente de la réplica.
func (c *PGClient) SummarizeCuentaCorriente(ctx context.Context, schemaName, tableName string) (map[string]CCClientSummary, error) {
	query, err := CCSummarySQL(schemaName, tableName)
	if err != nil {
		return nil, err
	}
	rows, err := c.pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return ScanCCSummaries(rows)
}

// LoadRowsWhereEquals carga todas las filas con column = value.
func (c *PGClient) LoadRowsWhereEquals(
	ctx context.Context,
	schemaName, tableName, column string,
	value interface{},
	orderBy []string,
) ([]map[string]interface{}, error) {
	query, err := RowsWhereEqualsSQL(schemaName, tableName, column, orderBy)
	if err != nil {
		return nil, err
	}
	rows, err := c.pool.Query(ctx, query, NormalizeParamValue(value))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRemoteRows(rows)
}

// RowsWhereEqualsSQL arma SELECT * ... WHERE column = $1 [ORDER BY ...].
func RowsWhereEqualsSQL(schemaName, tableName, column string, orderBy []string) (string, error) {
	for _, identifier := range []string{schemaName, tableName, column} {
		if !safeIdentifierRegex.MatchString(identifier) {
			return "", fmt.Errorf("invalid identifier %s", identifier)
		}
	}
	query := fmt.Sprintf(`SELECT * FROM %s.%s WHERE %s = $1`,
		quoteIdentifier(schemaName), quoteIdentifier(tableName), quoteIdentifier(column))
	if len(orderBy) > 0 {
		parts := make([]string, 0, len(orderBy))
		for _, name := range orderBy {
			if !safeIdentifierRegex.MatchString(name) {
				return "", fmt.Errorf("invalid order column %s", name)
			}
			parts = append(parts, quoteIdentifier(name))
		}
		query += " ORDER BY " + strings.Join(parts, ", ")
	}
	return query, nil
}

// --- Modo réplica -----------------------------------------------------------
//
// En Supabase, `cuenta_corriente` tiene el trigger tr_cuenta_corriente_modificacion
// (BEFORE INSERT OR UPDATE) que pisa fecha_modificacion/hora_modificacion con la
// fecha y hora del servidor (UTC). Para conservar el sello del ERP, los upserts
// de las tablas registradas corren con SET LOCAL session_replication_role =
// replica dentro de una transacción (no dispara triggers). Si el rol no tiene
// permiso, se recuerda y se sigue sin modo réplica: el dato se copia igual y
// solo el sello queda en UTC (como hoy con el poller por cliente).

var (
	replicaTables sync.Map // tableName -> true
	replicaDenied atomic.Bool
)

// EnableReplicaModeFor registra tablas cuyos upserts deben correr sin triggers.
func EnableReplicaModeFor(tableNames ...string) {
	for _, name := range tableNames {
		if strings.TrimSpace(name) != "" {
			replicaTables.Store(strings.TrimSpace(name), true)
		}
	}
}

// ReplicaModeActive indica si los upserts de la tabla usan modo réplica.
func ReplicaModeActive(tableName string) bool {
	if replicaDenied.Load() {
		return false
	}
	_, ok := replicaTables.Load(tableName)
	return ok
}

// ReplicaModeDenied: la base rechazó session_replication_role (falta permiso).
func ReplicaModeDenied() bool { return replicaDenied.Load() }

func isPermissionError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42501" || pgErr.Code == "55P02"
	}
	return strings.Contains(strings.ToLower(err.Error()), "permission denied")
}

// execUpsert ejecuta el INSERT ... ON CONFLICT, en modo réplica si corresponde.
func (c *PGClient) execUpsert(ctx context.Context, tableName, query string, values ...interface{}) error {
	if !ReplicaModeActive(tableName) {
		_, err := c.pool.Exec(ctx, query, values...)
		return err
	}
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica"); err != nil {
		if isPermissionError(err) {
			replicaDenied.Store(true)
			log.Printf("supabase: sin permiso para session_replication_role (%v); %s sigue sin modo réplica (sello en hora del servidor)", err, tableName)
			_ = tx.Rollback(ctx)
			_, plainErr := c.pool.Exec(ctx, query, values...)
			return plainErr
		}
		return err
	}
	if _, err = tx.Exec(ctx, query, values...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
