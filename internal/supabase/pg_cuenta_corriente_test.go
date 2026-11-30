package supabase

import (
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCCSummarySQLValidaIdentificadores(t *testing.T) {
	q, err := CCSummarySQL("public", "cuenta_corriente")
	if err != nil || !strings.Contains(q, `"public"."cuenta_corriente"`) || !strings.Contains(q, "GROUP BY clien_id") {
		t.Fatalf("sql inesperado: %v %s", err, q)
	}
	if _, err := CCSummarySQL("public", "x; drop table y"); err == nil {
		t.Fatal("identificador inválido debe fallar")
	}
}

func TestRowsWhereEqualsSQL(t *testing.T) {
	q, err := RowsWhereEqualsSQL("public", "cuenta_corriente", "clien_id", []string{"clien_id", "dia_movi"})
	if err != nil || !strings.HasSuffix(q, `ORDER BY "clien_id", "dia_movi"`) || !strings.Contains(q, `"clien_id" = $1`) {
		t.Fatalf("sql inesperado: %v %s", err, q)
	}
	if _, err := RowsWhereEqualsSQL("public", "t", "a b", nil); err == nil {
		t.Fatal("columna inválida debe fallar")
	}
}

func TestReplicaModeRegistro(t *testing.T) {
	if ReplicaModeActive("tabla_sin_registrar_cc") {
		t.Fatal("no registrada no usa modo réplica")
	}
	EnableReplicaModeFor("tabla_test_cc")
	if !ReplicaModeActive("tabla_test_cc") {
		t.Fatal("registrada usa modo réplica")
	}
}

func TestIsPermissionError(t *testing.T) {
	if !isPermissionError(&pgconn.PgError{Code: "42501"}) {
		t.Fatal("42501 es falta de permiso")
	}
	if isPermissionError(errors.New("timeout")) {
		t.Fatal("timeout no es permiso")
	}
}
