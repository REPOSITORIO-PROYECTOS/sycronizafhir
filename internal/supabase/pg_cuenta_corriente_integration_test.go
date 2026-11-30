package supabase

import (
	"context"
	"os"
	"testing"
)

// Corre solo con CC_PG_TEST_DSN (Postgres descartable). Recrea el esquema de
// Supabase de cuenta_corriente con su trigger de sello y verifica que el modo
// réplica conserve el sello del ERP y que el resumen por cliente funcione.
func TestCuentaCorrienteContraPostgresReal(t *testing.T) {
	dsn := os.Getenv("CC_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("CC_PG_TEST_DSN no seteada")
	}
	ctx := context.Background()
	c, err := NewPGClient(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	setup := []string{
		`DROP SCHEMA IF EXISTS cctest CASCADE`,
		`CREATE SCHEMA cctest`,
		`CREATE TABLE cctest.cuenta_corriente (clien_id smallint NOT NULL, dia_movi varchar(20) NOT NULL, cc_fecha date,
		  cc_debe numeric(12,2), cc_haber numeric(12,2), cc_saldo numeric(12,2), fecha_modificacion date,
		  hora_modificacion varchar(12), PRIMARY KEY (clien_id, dia_movi))`,
		`CREATE FUNCTION cctest.fn_mod() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		  NEW.fecha_modificacion := DATE '2000-01-01'; NEW.hora_modificacion := '99:99:99'; RETURN NEW; END $$`,
		`CREATE TRIGGER tr_mod BEFORE INSERT OR UPDATE ON cctest.cuenta_corriente FOR EACH ROW EXECUTE FUNCTION cctest.fn_mod()`,
	}
	for _, q := range setup {
		if _, err := c.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rows := []map[string]interface{}{
		{"clien_id": 7, "dia_movi": "0000-00000001", "cc_debe": "1000.50", "cc_haber": "0", "cc_saldo": "1000.50", "fecha_modificacion": "2026-11-30", "hora_modificacion": "08:51:06"},
		{"clien_id": 7, "dia_movi": "0000-00000002", "cc_debe": "2000.25", "cc_haber": "0", "cc_saldo": "3000.75", "fecha_modificacion": "2026-11-30", "hora_modificacion": "08:51:30"},
	}
	EnableReplicaModeFor("cuenta_corriente")
	if err := c.UpsertRows(ctx, "cctest", "cuenta_corriente", rows, []string{"clien_id", "dia_movi"}); err != nil {
		t.Fatal(err)
	}
	var hora string
	if err := c.pool.QueryRow(ctx, `SELECT hora_modificacion FROM cctest.cuenta_corriente WHERE dia_movi='0000-00000002'`).Scan(&hora); err != nil {
		t.Fatal(err)
	}
	wantHora := "08:51:30"
	if os.Getenv("CC_PG_TEST_EXPECT_DENIED") == "1" {
		wantHora = "99:99:99"
		if !ReplicaModeDenied() {
			t.Fatal("esperaba permiso denegado para el modo réplica")
		}
	}
	if hora != wantHora {
		t.Fatalf("sello: want %s got %s", wantHora, hora)
	}
	sum, err := c.SummarizeCuentaCorriente(ctx, "cctest", "cuenta_corriente")
	if err != nil {
		t.Fatal(err)
	}
	s := sum["7"]
	if s.Rows != 2 || s.MaxDiaMovi != "0000-00000002" || s.LastSaldo != 3000.75 || s.SumDebe != 3000.75 {
		t.Fatalf("resumen inesperado: %+v", s)
	}
	got, err := c.LoadRowsWhereEquals(ctx, "cctest", "cuenta_corriente", "clien_id", int64(7), []string{"clien_id", "dia_movi"})
	if err != nil || len(got) != 2 {
		t.Fatalf("carga por cliente: %v %d", err, len(got))
	}
	n, err := c.DeleteRowsByPrimaryKeys(ctx, "cctest", "cuenta_corriente", []string{"clien_id", "dia_movi"},
		[]map[string]interface{}{{"clien_id": 7, "dia_movi": "0000-00000001"}})
	if err != nil || n != 1 {
		t.Fatalf("borrado: %v %d", err, n)
	}
}
