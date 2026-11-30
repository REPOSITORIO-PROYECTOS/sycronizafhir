package sync

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"sycronizafhir/internal/db"
	"sycronizafhir/internal/supabase"
)

func ccRow(clien int, dia string, debe, haber, saldo float64) map[string]interface{} {
	return map[string]interface{}{
		"clien_id": clien, "dia_movi": dia, "cc_debe": debe, "cc_haber": haber, "cc_saldo": saldo,
		"fecha_modificacion": "2026-11-30", "hora_modificacion": "08:51:30",
	}
}

func TestDiffCCSummariesOrdenaPorDiferenciaDeSaldo(t *testing.T) {
	local := map[string]supabase.CCClientSummary{
		"1": {ClienID: "1", Rows: 3, MaxDiaMovi: "0003", LastSaldo: 100},
		"2": {ClienID: "2", Rows: 5, MaxDiaMovi: "0005", LastSaldo: 9000},
		"3": {ClienID: "3", Rows: 1, MaxDiaMovi: "0001", LastSaldo: 0},
	}
	remote := map[string]supabase.CCClientSummary{
		"1": {ClienID: "1", Rows: 3, MaxDiaMovi: "0003", LastSaldo: 100},
		"2": {ClienID: "2", Rows: 4, MaxDiaMovi: "0004", LastSaldo: 10},
		"9": {ClienID: "9", Rows: 2, MaxDiaMovi: "0002", LastSaldo: 50},
	}
	diffs := diffCCSummaries(local, remote)
	if len(diffs) != 3 {
		t.Fatalf("esperaba 3 distintos (2, 3 sin réplica, 9 solo nube), got %d", len(diffs))
	}
	if diffs[0].ClienID != "2" {
		t.Fatalf("primero el de mayor diferencia de saldo, got %s", diffs[0].ClienID)
	}
	for _, d := range diffs {
		if d.ClienID == "1" {
			t.Fatal("cliente igual no debe aparecer")
		}
	}
}

func TestCCSummariesEqualToleraCentavos(t *testing.T) {
	a := supabase.CCClientSummary{Rows: 2, MaxDiaMovi: "0002 ", LastSaldo: 3000.75, SumDebe: 1, SumHaber: 2}
	b := supabase.CCClientSummary{Rows: 2, MaxDiaMovi: "0002", LastSaldo: 3000.7500001, SumDebe: 1, SumHaber: 2}
	if !ccSummariesEqual(a, b) {
		t.Fatal("diferencia de redondeo no debe contar")
	}
	b.SumHaber = 2.5
	if ccSummariesEqual(a, b) {
		t.Fatal("sumas distintas deben contar (pago aplicado en el medio)")
	}
}

func TestPlanCCClientAltasCambiosYBajasIgnorandoSello(t *testing.T) {
	local := []map[string]interface{}{
		ccRow(42, "0001", 100, 0, 100),
		ccRow(42, "0002", 0, 50, 50),
		ccRow(42, "0004", 30, 0, 80),
	}
	remote := []map[string]interface{}{
		ccRow(42, "0001", 100, 0, 100),
		ccRow(42, "0002", 0, 40, 60),
		ccRow(42, "0003", 999, 0, 1059),
	}
	// sello en UTC por el trigger: no debe forzar update
	remote[0]["hora_modificacion"] = "18:05:56"
	plan := planCCClient(local, remote)
	if plan.Unchanged != 1 || len(plan.Upserts) != 2 || len(plan.Deletes) != 1 {
		t.Fatalf("plan inesperado: %+v", plan)
	}
	if plan.Deletes[0]["dia_movi"] != "0003" {
		t.Fatalf("debe borrar el movimiento anulado en el ERP, got %v", plan.Deletes[0])
	}
}

func TestPlanCCClientPKConRelleno(t *testing.T) {
	local := []map[string]interface{}{ccRow(7, "0000-0001", 1, 0, 1)}
	remote := []map[string]interface{}{ccRow(7, "0000-0001   ", 1, 0, 1)}
	plan := planCCClient(local, remote)
	if plan.Unchanged != 1 || len(plan.Deletes) != 0 || len(plan.Upserts) != 0 {
		t.Fatalf("char(n) con relleno no debe duplicar ni borrar: %+v", plan)
	}
}

func TestCCClientDeletesUnsafe(t *testing.T) {
	if !ccClientDeletesUnsafe(0, 10, 10) {
		t.Fatal("ERP vacío para el cliente: no borrar")
	}
	if ccClientDeletesUnsafe(100, 102, 2) {
		t.Fatal("pocas bajas deben pasar")
	}
	if !ccClientDeletesUnsafe(10, 200, 190) {
		t.Fatal("borrar más de la mitad debe bloquearse")
	}
}

func TestCCSourceLooksPartial(t *testing.T) {
	remote := map[string]supabase.CCClientSummary{"1": {Rows: 1000}}
	if !ccSourceLooksPartial(map[string]supabase.CCClientSummary{}, remote) {
		t.Fatal("ERP vacío es parcial")
	}
	if !ccSourceLooksPartial(map[string]supabase.CCClientSummary{"1": {Rows: 100}}, remote) {
		t.Fatal("ERP con 10% de la nube es parcial")
	}
	if ccSourceLooksPartial(map[string]supabase.CCClientSummary{"1": {Rows: 1200}}, remote) {
		t.Fatal("ERP con más filas no es parcial")
	}
}

// ---- fakes ----

type fakeCCLocal struct {
	rows    map[int64][]map[string]interface{}
	updated []map[string]interface{}
	summary map[string]supabase.CCClientSummary
}

func (f *fakeCCLocal) LoadUpdatedRows(context.Context, string, string, time.Time) ([]map[string]interface{}, error) {
	return f.updated, nil
}
func (f *fakeCCLocal) LoadTableModifiedAtMeta(context.Context, string, string) (db.TableModifiedAtMeta, error) {
	return db.TableModifiedAtMeta{FechaIsDate: true, HasHoraModificacion: true}, nil
}
func (f *fakeCCLocal) SummarizeCuentaCorriente(context.Context, string, string) (map[string]supabase.CCClientSummary, error) {
	return f.summary, nil
}
func (f *fakeCCLocal) LoadRowsWhereEquals(_ context.Context, _, _, _ string, v interface{}, _ []string) ([]map[string]interface{}, error) {
	return f.rows[v.(int64)], nil
}

type fakeCCRemote struct {
	fakeCCLocal
	upserts  int
	deletes  int
	failSumm bool
}

func (f *fakeCCRemote) TableExists(context.Context, string, string) (bool, error) { return true, nil }
func (f *fakeCCRemote) UpsertRows(_ context.Context, _, _ string, rows []map[string]interface{}, _ []string) error {
	f.upserts += len(rows)
	return nil
}
func (f *fakeCCRemote) DeleteRowsByPrimaryKeys(_ context.Context, _, _ string, _ []string, pk []map[string]interface{}) (int64, error) {
	f.deletes += len(pk)
	return int64(len(pk)), nil
}
func (f *fakeCCRemote) SummarizeCuentaCorriente(context.Context, string, string) (map[string]supabase.CCClientSummary, error) {
	if f.failSumm {
		return nil, errors.New("boom")
	}
	return f.summary, nil
}

func newTestCCWorker(local *fakeCCLocal, remote *fakeCCRemote, dry bool) *CuentaCorrienteWorker {
	return &CuentaCorrienteWorker{local: local, remote: remote, sourceSchema: "public", maxClients: 10, maxDeletes: 100, dryRun: dry, now: time.Now}
}

func TestRunReconcileCopiaYBorra(t *testing.T) {
	local := &fakeCCLocal{
		rows: map[int64][]map[string]interface{}{42: {ccRow(42, "0001", 100, 0, 100), ccRow(42, "0002", 50, 0, 150)}},
		summary: map[string]supabase.CCClientSummary{
			"42": {ClienID: "42", Rows: 2, MaxDiaMovi: "0002", LastSaldo: 150, SumDebe: 150},
		},
	}
	remote := &fakeCCRemote{fakeCCLocal: fakeCCLocal{
		rows: map[int64][]map[string]interface{}{42: {ccRow(42, "0001", 100, 0, 100), ccRow(42, "0001X", 7, 0, 107)}},
		summary: map[string]supabase.CCClientSummary{
			"42": {ClienID: "42", Rows: 2, MaxDiaMovi: "0001X", LastSaldo: 107, SumDebe: 107},
		},
	}}
	res, err := newTestCCWorker(local, remote, false).runReconcile(context.Background())
	if err != nil || res == nil {
		t.Fatalf("err %v res %v", err, res)
	}
	if remote.upserts != 1 || remote.deletes != 1 || res.ClientsProcessed != 1 {
		t.Fatalf("esperaba 1 alta y 1 baja: upserts=%d deletes=%d res=%+v", remote.upserts, remote.deletes, res)
	}
}

func TestRunReconcileDryRunNoEscribe(t *testing.T) {
	local := &fakeCCLocal{
		rows:    map[int64][]map[string]interface{}{5: {ccRow(5, "0001", 1, 0, 1)}},
		summary: map[string]supabase.CCClientSummary{"5": {ClienID: "5", Rows: 1, MaxDiaMovi: "0001", LastSaldo: 1, SumDebe: 1}},
	}
	remote := &fakeCCRemote{fakeCCLocal: fakeCCLocal{summary: map[string]supabase.CCClientSummary{}}}
	res, err := newTestCCWorker(local, remote, true).runReconcile(context.Background())
	if err != nil || res == nil || res.Upserted != 1 {
		t.Fatalf("simulación debe contar 1 alta: %v %+v", err, res)
	}
	if remote.upserts != 0 || remote.deletes != 0 {
		t.Fatal("simulación no debe escribir")
	}
}

func TestRunReconcileAbortaConERPVacio(t *testing.T) {
	local := &fakeCCLocal{summary: map[string]supabase.CCClientSummary{}}
	remote := &fakeCCRemote{fakeCCLocal: fakeCCLocal{
		rows:    map[int64][]map[string]interface{}{1: {ccRow(1, "0001", 1, 0, 1)}},
		summary: map[string]supabase.CCClientSummary{"1": {ClienID: "1", Rows: 1}},
	}}
	res, err := newTestCCWorker(local, remote, false).runReconcile(context.Background())
	if err != nil || res != nil || remote.deletes != 0 {
		t.Fatalf("con ERP vacío no debe hacer nada: %v %+v deletes=%d", err, res, remote.deletes)
	}
}

func TestRunReconcileRespetaTopeDeClientes(t *testing.T) {
	local := &fakeCCLocal{rows: map[int64][]map[string]interface{}{}, summary: map[string]supabase.CCClientSummary{}}
	remote := &fakeCCRemote{fakeCCLocal: fakeCCLocal{summary: map[string]supabase.CCClientSummary{}}}
	for i := int64(1); i <= 25; i++ {
		id := supabase.CCClientSummary{Rows: 1, MaxDiaMovi: "0001", LastSaldo: float64(i)}
		sid := strconv.FormatInt(i, 10)
		id.ClienID = sid
		local.summary[sid] = id
		local.rows[i] = []map[string]interface{}{ccRow(int(i), "0001", float64(i), 0, float64(i))}
	}
	w := newTestCCWorker(local, remote, false)
	res, err := w.runReconcile(context.Background())
	if err != nil || res.ClientsProcessed != 10 || res.Pending != 15 {
		t.Fatalf("tope 10 clientes por ciclo: %v %+v", err, res)
	}
}

func TestRunIncrementalSubeYAvanzaCheckpoint(t *testing.T) {
	local := &fakeCCLocal{updated: []map[string]interface{}{
		{"clien_id": 42, "dia_movi": "0002", "fecha_modificacion": time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), "hora_modificacion": "08:51:30"},
	}}
	remote := &fakeCCRemote{}
	state := &memState{values: map[string]string{}}
	w := newTestCCWorker(local, remote, false)
	w.state = state
	n, err := w.runIncremental(context.Background())
	if err != nil || n != 1 || remote.upserts != 1 {
		t.Fatalf("incremental: n=%d err=%v upserts=%d", n, err, remote.upserts)
	}
	if _, ok := state.values[cuentaCorrienteStateKey]; !ok {
		t.Fatal("debe guardar checkpoint")
	}
}

type memState struct{ values map[string]string }

func (m *memState) GetStateValue(_ context.Context, k string) (string, bool, error) {
	v, ok := m.values[k]
	return v, ok, nil
}
func (m *memState) SetStateValue(_ context.Context, k, v string) error {
	m.values[k] = v
	return nil
}
