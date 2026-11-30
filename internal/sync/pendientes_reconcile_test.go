package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"sycronizafhir/internal/config"
	"sycronizafhir/internal/db"
)

func pend(ped, prod string, cantidad interface{}, fecha, hora interface{}) map[string]interface{} {
	return map[string]interface{}{
		"ped_id": ped, "prod_id": prod, "clien_id": int16(1), "cantidad": cantidad,
		"cantidad_original": "7.00", "fecha": "2026-09-29",
		"fecha_modificacion": fecha, "hora_modificacion": hora,
	}
}

// Checkpoint del inbound: 28/11 12:00 hora Argentina (15:00 UTC).
var testCheckpoint = time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)

func TestPlanEntregaParcialEnERPActualizaNube(t *testing.T) {
	// Fila vieja: el ERP bajó la cantidad sin sellar fecha_modificacion.
	local := []map[string]interface{}{pend("0000-00000010", "00100010", "2.00", nil, nil)}
	remote := []map[string]interface{}{pend("0000-00000010", "00100010", "7.00", nil, nil)}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if len(plan.Updates) != 1 || len(plan.Inserts) != 0 || len(plan.Deletes) != 0 {
		t.Fatalf("plan=%+v", plan)
	}
	if plan.Updates[0]["cantidad"] != "2.00" {
		t.Fatalf("debe copiar la cantidad del ERP, got %v", plan.Updates[0]["cantidad"])
	}
}

func TestPlanBorradoEnERPBorraEnNube(t *testing.T) {
	local := []map[string]interface{}{pend("P1", "X", "1.00", nil, nil)}
	remote := []map[string]interface{}{
		pend("P1", "X", "1.00", nil, nil),
		pend("P2", "Y", "3.00", nil, nil),
	}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if len(plan.Deletes) != 1 || plan.Deletes[0]["ped_id"] != "P2" || plan.Unchanged != 1 {
		t.Fatalf("plan=%+v", plan)
	}
	if len(plan.Deletes[0]) != 2 {
		t.Fatalf("delete debe llevar solo PK, got %v", plan.Deletes[0])
	}
}

func TestPlanAltaEnERPInsertaEnNube(t *testing.T) {
	local := []map[string]interface{}{pend("P9", "Z", "1.00", "2026-11-30", "08:00:00")}
	plan := planPendientesReconcile(local, nil, pendPK, testCheckpoint, true)
	if len(plan.Inserts) != 1 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestPlanCambioDeTiendaPendienteDeInboundSeProtege(t *testing.T) {
	// Tienda bajó a 0 a las 12:30 (después del checkpoint 12:00): el inbound no lo vio.
	local := []map[string]interface{}{pend("P1", "X", "4.00", "2026-11-20", "09:00:00")}
	remote := []map[string]interface{}{pend("P1", "X", "0.00", "2026-11-28", "12:30:00")}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if plan.Protected != 1 || len(plan.Updates) != 0 || len(plan.Deletes) != 0 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestPlanCambioDeTiendaYaProcesadoGanaERP(t *testing.T) {
	// Cambio de tienda a las 09:00 (antes del checkpoint - 10 min): el inbound ya lo
	// vio; si el ERP difiere, el ERP es la verdad (p. ej. entregó después).
	local := []map[string]interface{}{pend("P1", "X", "1.00", "2026-11-20", "09:00:00")}
	remote := []map[string]interface{}{pend("P1", "X", "3.00", "2026-11-28", "09:00:00")}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if len(plan.Updates) != 1 || plan.Protected != 0 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestPlanCambioDentroDelMargenDelInboundSeProtege(t *testing.T) {
	// 11:55 está dentro del lookback de 10 min del checkpoint 12:00.
	local := []map[string]interface{}{pend("P1", "X", "1.00", "2026-11-20", "09:00:00")}
	remote := []map[string]interface{}{pend("P1", "X", "3.00", "2026-11-28", "11:55:00")}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if plan.Protected != 1 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestPlanSinCheckpointProtegeCambioNubeMasNuevo(t *testing.T) {
	local := []map[string]interface{}{pend("P1", "X", "1.00", "2026-11-20", "09:00:00")}
	remote := []map[string]interface{}{pend("P1", "X", "3.00", "2026-11-21", "09:00:00")}
	plan := planPendientesReconcile(local, remote, pendPK, time.Time{}, false)
	if plan.Protected != 1 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestPlanIgualesConTiposDistintosNoCambia(t *testing.T) {
	var num pgtype.Numeric
	if err := num.Scan("7.00"); err != nil {
		t.Fatal(err)
	}
	fecha := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
	local := []map[string]interface{}{{
		"ped_id": "0000-00000010", "prod_id": "00100010 ", "clien_id": int16(1),
		"cantidad": num, "fecha": fecha, "fecha_modificacion": nil, "hora_modificacion": nil,
		"columna_solo_erp": "x",
	}}
	remote := []map[string]interface{}{{
		"ped_id": "0000-00000010", "prod_id": "00100010", "clien_id": int32(1),
		"cantidad": "7", "fecha": "2026-09-29", "fecha_modificacion": nil, "hora_modificacion": nil,
	}}
	plan := planPendientesReconcile(local, remote, pendPK, testCheckpoint, true)
	if plan.Unchanged != 1 || len(plan.Updates)+len(plan.Inserts)+len(plan.Deletes) != 0 {
		t.Fatalf("plan=%+v", plan)
	}
}

func TestDeletesLookUnsafe(t *testing.T) {
	cases := []struct {
		local, remote, deletes int
		want                   bool
	}{
		{0, 100, 1, true},        // ERP vacío
		{1500, 2280, 580, false}, // caso real: ~25 % viejos
		{100, 2280, 2180, true},  // más de la mitad
		{10, 40, 30, false},      // pocas filas: debajo del mínimo de la guarda
		{10, 10, 0, false},
	}
	for _, c := range cases {
		if got := deletesLookUnsafe(c.local, c.remote, c.deletes); got != c.want {
			t.Fatalf("deletesLookUnsafe(%d,%d,%d)=%v want %v", c.local, c.remote, c.deletes, got, c.want)
		}
	}
}

// ---- worker con fakes ----

type fakeReconcileLocal struct {
	tables []db.SyncTable
	rows   []map[string]interface{}
}

func (f *fakeReconcileLocal) ListSyncTables(_ context.Context, _ string, _ []string) ([]db.SyncTable, error) {
	return f.tables, nil
}

func (f *fakeReconcileLocal) LoadTableRowsChunk(_ context.Context, _, _ string, offset, limit int, _ []string) ([]map[string]interface{}, error) {
	if offset >= len(f.rows) {
		return nil, nil
	}
	end := offset + limit
	if end > len(f.rows) {
		end = len(f.rows)
	}
	return f.rows[offset:end], nil
}

type fakeReconcileRemote struct {
	rows     []map[string]interface{}
	fresh    []map[string]interface{} // lo que devuelve la relectura por PK (nil = rows)
	upserted []map[string]interface{}
	deleted  []map[string]interface{}
}

func (f *fakeReconcileRemote) TableExists(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}

func (f *fakeReconcileRemote) LoadAllRows(_ context.Context, _, _ string, _ []string) ([]map[string]interface{}, error) {
	out := make([]map[string]interface{}, 0, len(f.rows))
	for _, row := range f.rows {
		copyRow := make(map[string]interface{}, len(row))
		for k, v := range row {
			copyRow[k] = v
		}
		out = append(out, copyRow)
	}
	return out, nil
}

func (f *fakeReconcileRemote) LoadRowsByPrimaryKeys(_ context.Context, _, _ string, _ []string, _ []map[string]interface{}) ([]map[string]interface{}, error) {
	if f.fresh != nil {
		return f.fresh, nil
	}
	return f.rows, nil
}

func (f *fakeReconcileRemote) UpsertRows(_ context.Context, _, _ string, rows []map[string]interface{}, _ []string) error {
	f.upserted = append(f.upserted, rows...)
	return nil
}

func (f *fakeReconcileRemote) DeleteRowsByPrimaryKeys(_ context.Context, _, _ string, _ []string, pkRows []map[string]interface{}) (int64, error) {
	f.deleted = append(f.deleted, pkRows...)
	return int64(len(pkRows)), nil
}

type fakeReconcileState struct{ value string }

func (f fakeReconcileState) GetStateValue(_ context.Context, _ string) (string, bool, error) {
	return f.value, f.value != "", nil
}

func newTestReconcileWorker(local *fakeReconcileLocal, remote *fakeReconcileRemote, enabled bool) *PendientesReconcileWorker {
	return &PendientesReconcileWorker{
		local:        local,
		remote:       remote,
		state:        fakeReconcileState{value: testCheckpoint.Format(time.RFC3339Nano)},
		sourceSchema: "public",
		interval:     time.Minute,
		loadSyncCfg: func() (config.SyncTablesConfig, error) {
			cfg := config.DefaultSyncTablesConfig()
			if enabled {
				cfg.EnabledTables = append(cfg.EnabledTables, "pendientes")
			}
			return cfg, nil
		},
	}
}

func pendTable() []db.SyncTable {
	return []db.SyncTable{{Name: "pendientes", PrimaryKeys: pendPK}}
}

func TestReconcileWorkerCicloCompletoNoPoneHoraActual(t *testing.T) {
	local := &fakeReconcileLocal{tables: pendTable(), rows: []map[string]interface{}{
		pend("VIEJO", "A", "2.00", nil, nil),                 // entrega parcial sin sello
		pend("NUEVO", "B", "1.00", "2026-11-30", "08:00:00"), // alta
		pend("IGUAL", "C", "5.00", "2026-11-10", "10:00:00"),
		pend("TIENDA", "D", "4.00", "2026-11-20", "09:00:00"),
	}}
	remote := &fakeReconcileRemote{rows: []map[string]interface{}{
		pend("VIEJO", "A", "7.00", nil, nil),
		pend("IGUAL", "C", "5.00", "2026-11-10", "10:00:00"),
		pend("TIENDA", "D", "0.00", "2026-11-28", "12:30:00"), // pendiente de inbound
		pend("ENTREGADO", "E", "3.00", nil, nil),              // ya no existe en ERP
	}}
	w := newTestReconcileWorker(local, remote, true)
	res, err := w.runCycle(context.Background())
	if err != nil || res == nil {
		t.Fatalf("runCycle err=%v res=%v", err, res)
	}
	if res.Inserted != 1 || res.Updated != 1 || res.Deleted != 1 || res.Protected != 1 || res.Unchanged != 1 {
		t.Fatalf("res=%+v", res)
	}
	if len(remote.upserted) != 2 {
		t.Fatalf("upserted=%v", remote.upserted)
	}
	for _, row := range remote.upserted {
		switch row["ped_id"] {
		case "VIEJO":
			if row["cantidad"] != "2.00" || row["fecha_modificacion"] != nil || row["hora_modificacion"] != nil {
				t.Fatalf("VIEJO debe llevar valores y sello del ERP (nil), got %v", row)
			}
		case "NUEVO":
			if row["fecha_modificacion"] != "2026-11-30" || row["hora_modificacion"] != "08:00:00" {
				t.Fatalf("NUEVO debe conservar el sello del ERP, got %v", row)
			}
		default:
			t.Fatalf("upsert inesperado: %v", row)
		}
	}
	if len(remote.deleted) != 1 || remote.deleted[0]["ped_id"] != "ENTREGADO" {
		t.Fatalf("deleted=%v", remote.deleted)
	}
}

func TestReconcileWorkerSaltaFilaQueCambioDuranteElCiclo(t *testing.T) {
	local := &fakeReconcileLocal{tables: pendTable(), rows: []map[string]interface{}{
		pend("P1", "A", "2.00", nil, nil),
	}}
	remote := &fakeReconcileRemote{
		rows:  []map[string]interface{}{pend("P1", "A", "7.00", nil, nil)},
		fresh: []map[string]interface{}{pend("P1", "A", "0.00", "2026-11-30", "08:01:00")},
	}
	w := newTestReconcileWorker(local, remote, true)
	res, err := w.runCycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedRace != 1 || res.Updated != 0 || len(remote.upserted) != 0 {
		t.Fatalf("res=%+v upserted=%v", res, remote.upserted)
	}
}

func TestReconcileWorkerERPVacioNoBorra(t *testing.T) {
	local := &fakeReconcileLocal{tables: pendTable()}
	remote := &fakeReconcileRemote{rows: []map[string]interface{}{pend("P1", "A", "1.00", nil, nil)}}
	w := newTestReconcileWorker(local, remote, true)
	res, err := w.runCycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.DeletesBlocked || len(remote.deleted) != 0 {
		t.Fatalf("ERP vacío no debe borrar la réplica: res=%+v deleted=%v", res, remote.deleted)
	}
}

func TestReconcileWorkerTablaNoHabilitadaNoHaceNada(t *testing.T) {
	local := &fakeReconcileLocal{tables: pendTable(), rows: []map[string]interface{}{pend("P1", "A", "1.00", nil, nil)}}
	remote := &fakeReconcileRemote{}
	w := newTestReconcileWorker(local, remote, false)
	res, err := w.runCycle(context.Background())
	if err != nil || res != nil || len(remote.upserted) != 0 {
		t.Fatalf("res=%v err=%v upserted=%v", res, err, remote.upserted)
	}
}

func TestReconcileWorkerErrorDeConfig(t *testing.T) {
	w := newTestReconcileWorker(&fakeReconcileLocal{}, &fakeReconcileRemote{}, true)
	w.loadSyncCfg = func() (config.SyncTablesConfig, error) { return config.SyncTablesConfig{}, errors.New("boom") }
	if _, err := w.runCycle(context.Background()); err == nil {
		t.Fatal("debe propagar el error de config")
	}
}

func TestReconcileWorkerDeshabilitadoConIntervaloCero(t *testing.T) {
	w := newTestReconcileWorker(&fakeReconcileLocal{}, &fakeReconcileRemote{}, true)
	w.interval = 0
	done := make(chan struct{})
	go func() { w.Run(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("con intervalo 0 Run debe volver de inmediato")
	}
}
