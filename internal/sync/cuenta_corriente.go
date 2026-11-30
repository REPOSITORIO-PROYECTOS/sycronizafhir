package sync

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"sycronizafhir/internal/config"
	"sycronizafhir/internal/db"
	"sycronizafhir/internal/monitor"
	"sycronizafhir/internal/supabase"
)

// Cuenta corriente ERP (Gestiona) → Supabase.
//
// Hasta 1.6.29 `cuenta_corriente` no estaba en enabled_tables (se sacó en 1.5.14
// por un error de encoding ya corregido) y la réplica solo se actualizaba cuando
// un cliente abría "Mi perfil" (poller cc-sync, un cliente por vez). Resultado:
// el 30/11/2026, 532 de 1.403 clientes tenían otro saldo en Supabase.
//
// Este worker tiene dos ciclos independientes:
//   - incremental (CUENTA_CORRIENTE_SYNC_SECONDS, default 60): sube las filas con
//     fecha/hora de modificación posterior al checkpoint propio;
//   - reconcile (CUENTA_CORRIENTE_RECONCILE_MINUTES, default 30): compara un
//     resumen por cliente (cantidad, último dia_movi, último saldo, sumas debe y
//     haber) y vuelve a copiar a los que difieren: altas, cambios y bajas de
//     movimientos que ya no existen en el ERP (anulados/borrados).
//
// Va por fuera de enabled_tables a propósito: la auditoría genérica compara
// fila por fila con hash (412 mil filas) y el sello de Supabase puede diferir.

const (
	cuentaCorrienteTable          = "cuenta_corriente"
	cuentaCorrienteStateKey       = "cuenta_corriente_outbound_since"
	cuentaCorrienteReconcileDelay = 3 * time.Minute
	// Un cliente no se borra entero ni pierde más de esta fracción de su réplica
	// en un ciclo (salvo que sean pocas filas): probable lectura parcial.
	ccMaxClientDeleteRatio = 0.5
	ccMinClientDeleteGuard = 20
	ccMoneyTolerance       = 0.005
)

var cuentaCorrientePK = []string{"clien_id", "dia_movi"}

// Columnas que no se comparan: el sello puede venir del trigger de Supabase (UTC)
// cuando no hay permiso para el modo réplica.
var ccIgnoredCompareColumns = map[string]bool{
	"fecha_modificacion": true,
	"hora_modificacion":  true,
}

type ccLocalSource interface {
	LoadUpdatedRows(ctx context.Context, schemaName, tableName string, since time.Time) ([]map[string]interface{}, error)
	LoadTableModifiedAtMeta(ctx context.Context, schemaName, tableName string) (db.TableModifiedAtMeta, error)
	SummarizeCuentaCorriente(ctx context.Context, schemaName, tableName string) (map[string]supabase.CCClientSummary, error)
	LoadRowsWhereEquals(ctx context.Context, schemaName, tableName, column string, value interface{}, orderBy []string) ([]map[string]interface{}, error)
}

type ccRemoteTarget interface {
	TableExists(ctx context.Context, schemaName, tableName string) (bool, error)
	UpsertRows(ctx context.Context, schemaName, tableName string, rows []map[string]interface{}, conflictColumns []string) error
	DeleteRowsByPrimaryKeys(ctx context.Context, schemaName, tableName string, pkColumns []string, pkRows []map[string]interface{}) (int64, error)
	SummarizeCuentaCorriente(ctx context.Context, schemaName, tableName string) (map[string]supabase.CCClientSummary, error)
	LoadRowsWhereEquals(ctx context.Context, schemaName, tableName, column string, value interface{}, orderBy []string) ([]map[string]interface{}, error)
}

type ccStateStore interface {
	GetStateValue(ctx context.Context, key string) (string, bool, error)
	SetStateValue(ctx context.Context, key, value string) error
}

// CuentaCorrienteWorker sincroniza la cuenta corriente.
type CuentaCorrienteWorker struct {
	local             ccLocalSource
	remote            ccRemoteTarget
	state             ccStateStore
	sourceSchema      string
	syncInterval      time.Duration
	reconcileInterval time.Duration
	maxClients        int
	maxDeletes        int
	dryRun            bool
	runtime           *monitor.Runtime
	loadSyncCfg       func() (config.SyncTablesConfig, error)
	now               func() time.Time
}

func NewCuentaCorrienteWorker(
	localPG *db.LocalPG,
	remotePG *supabase.PGClient,
	queue *db.QueueSQLite,
	cfg config.Config,
	runtime *monitor.Runtime,
) *CuentaCorrienteWorker {
	supabase.EnableReplicaModeFor(cuentaCorrienteTable)
	return &CuentaCorrienteWorker{
		local:             localPG,
		remote:            remotePG,
		state:             queue,
		sourceSchema:      cfg.SourceSchema,
		syncInterval:      cfg.CuentaCorrienteSyncInterval,
		reconcileInterval: cfg.CuentaCorrienteReconcileInterval,
		maxClients:        cfg.CuentaCorrienteReconcileMaxClients,
		maxDeletes:        cfg.CuentaCorrienteReconcileMaxDeletes,
		dryRun:            cfg.CuentaCorrienteDryRun,
		runtime:           runtime,
		loadSyncCfg:       config.LoadSyncTablesConfig,
		now:               time.Now,
	}
}

// CuentaCorrienteDedicatedSync: el outbound genérico no debe tocar la tabla.
func CuentaCorrienteDedicatedSync(cfg config.Config) bool {
	return cfg.CuentaCorrienteSyncInterval > 0 || cfg.CuentaCorrienteReconcileInterval > 0
}

func (w *CuentaCorrienteWorker) addLog(message string) {
	log.Print(message)
	if w.runtime != nil {
		w.runtime.AddLog(message)
	}
}

func (w *CuentaCorrienteWorker) setStatus(component, status, message string) {
	if w.runtime != nil {
		w.runtime.SetComponentStatus(component, status, message)
	}
}

func (w *CuentaCorrienteWorker) dryRunPrefix() string {
	if w.dryRun {
		return "[simulación] "
	}
	return ""
}

func (w *CuentaCorrienteWorker) remoteTable() string {
	if w.loadSyncCfg == nil {
		return cuentaCorrienteTable
	}
	cfg, err := w.loadSyncCfg()
	if err != nil {
		return cuentaCorrienteTable
	}
	return cfg.ResolveRemoteTable(cuentaCorrienteTable)
}

// Run lanza los dos ciclos y espera a que termine el contexto.
func (w *CuentaCorrienteWorker) Run(ctx context.Context) {
	if w.syncInterval <= 0 && w.reconcileInterval <= 0 {
		w.setStatus("cuenta_corriente", "disabled", "CUENTA_CORRIENTE_SYNC_SECONDS=0 y CUENTA_CORRIENTE_RECONCILE_MINUTES=0")
		w.addLog("cuenta corriente: sync deshabilitada")
		<-ctx.Done()
		return
	}
	if w.dryRun {
		w.addLog("cuenta corriente: CUENTA_CORRIENTE_DRY_RUN=1, solo se registra lo que haría")
	}
	done := make(chan struct{}, 2)
	go func() {
		w.loop(ctx, "cuenta_corriente", 0, w.syncInterval, w.runIncrementalAndReport)
		done <- struct{}{}
	}()
	go func() {
		w.loop(ctx, "cuenta_corriente_reconcile", cuentaCorrienteReconcileDelay, w.reconcileInterval, w.runReconcileAndReport)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func (w *CuentaCorrienteWorker) loop(ctx context.Context, component string, delay, interval time.Duration, run func(context.Context)) {
	if interval <= 0 {
		w.setStatus(component, "disabled", "intervalo 0")
		return
	}
	w.setStatus(component, "running", "worker iniciado")
	if delay > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
	run(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run(ctx)
		}
	}
}

// ---- Incremental -------------------------------------------------------------

func (w *CuentaCorrienteWorker) runIncrementalAndReport(ctx context.Context) {
	sent, err := w.runIncremental(ctx)
	if err != nil {
		w.setStatus("cuenta_corriente", "error", err.Error())
		w.addLog(fmt.Sprintf("cuenta corriente: error incremental (%v)", err))
		return
	}
	w.setStatus("cuenta_corriente", "running", fmt.Sprintf("ciclo OK - %d fila(s)", sent))
	if sent > 0 {
		w.addLog(fmt.Sprintf("%scuenta corriente: subidas %d fila(s) nuevas o modificadas%s", w.dryRunPrefix(), sent, replicaSuffix()))
	}
}

func replicaSuffix() string {
	if supabase.ReplicaModeDenied() {
		return " (sin modo réplica: sello en hora del servidor)"
	}
	return ""
}

func (w *CuentaCorrienteWorker) checkpoint(ctx context.Context) time.Time {
	fallback := w.now().UTC().Add(-24 * time.Hour)
	if w.state == nil {
		return fallback
	}
	raw, ok, err := w.state.GetStateValue(ctx, cuentaCorrienteStateKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return fallback
	}
	return parsed.UTC()
}

func (w *CuentaCorrienteWorker) runIncremental(ctx context.Context) (int, error) {
	since := w.checkpoint(ctx)
	rows, err := w.local.LoadUpdatedRows(ctx, w.sourceSchema, cuentaCorrienteTable, since)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	if !w.dryRun {
		if err = w.remote.UpsertRows(ctx, "public", w.remoteTable(), rows, cuentaCorrientePK); err != nil {
			return 0, err
		}
	}
	meta, err := w.local.LoadTableModifiedAtMeta(ctx, w.sourceSchema, cuentaCorrienteTable)
	if err != nil {
		return len(rows), nil
	}
	if maxAt, ok := db.MaxRowModifiedAt(rows, meta); ok && maxAt.After(since) && w.state != nil && !w.dryRun {
		if setErr := w.state.SetStateValue(ctx, cuentaCorrienteStateKey, maxAt.UTC().Format(time.RFC3339Nano)); setErr != nil {
			log.Printf("cuenta corriente: no se pudo guardar checkpoint: %v", setErr)
		}
	}
	return len(rows), nil
}

// ---- Reconcile por cliente ------------------------------------------------------

type ccClientDiff struct {
	ClienID   string
	SaldoDiff float64
	Local     supabase.CCClientSummary
	Remote    supabase.CCClientSummary
	HasLocal  bool
	HasRemote bool
}

func ccMoneyEqual(a, b float64) bool { return math.Abs(a-b) < ccMoneyTolerance }

func ccSummariesEqual(a, b supabase.CCClientSummary) bool {
	return a.Rows == b.Rows &&
		strings.TrimSpace(a.MaxDiaMovi) == strings.TrimSpace(b.MaxDiaMovi) &&
		ccMoneyEqual(a.LastSaldo, b.LastSaldo) &&
		ccMoneyEqual(a.SumDebe, b.SumDebe) &&
		ccMoneyEqual(a.SumHaber, b.SumHaber)
}

// diffCCSummaries devuelve los clientes que difieren, primero los de mayor
// diferencia de saldo (los que más confunden en la tienda).
func diffCCSummaries(local, remote map[string]supabase.CCClientSummary) []ccClientDiff {
	out := make([]ccClientDiff, 0)
	for id, l := range local {
		r, ok := remote[id]
		if ok && ccSummariesEqual(l, r) {
			continue
		}
		d := ccClientDiff{ClienID: id, Local: l, Remote: r, HasLocal: true, HasRemote: ok}
		d.SaldoDiff = math.Abs(l.LastSaldo - r.LastSaldo)
		out = append(out, d)
	}
	for id, r := range remote {
		if _, ok := local[id]; ok {
			continue
		}
		out = append(out, ccClientDiff{ClienID: id, Remote: r, HasRemote: true, SaldoDiff: math.Abs(r.LastSaldo)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SaldoDiff != out[j].SaldoDiff {
			return out[i].SaldoDiff > out[j].SaldoDiff
		}
		return out[i].ClienID < out[j].ClienID
	})
	return out
}

func ccRowsEqual(local, remote map[string]interface{}) bool {
	for column, localValue := range local {
		if ccIgnoredCompareColumns[column] {
			continue
		}
		remoteValue, ok := remote[column]
		if !ok {
			continue
		}
		if !reconcileValuesEqual(localValue, remoteValue) {
			return false
		}
	}
	return true
}

type ccClientPlan struct {
	Upserts   []map[string]interface{}
	Deletes   []map[string]interface{}
	Unchanged int
}

func planCCClient(localRows, remoteRows []map[string]interface{}) ccClientPlan {
	plan := ccClientPlan{}
	remoteByKey := make(map[string]map[string]interface{}, len(remoteRows))
	for _, row := range remoteRows {
		if key, ok := reconcilePKKey(row, cuentaCorrientePK); ok {
			remoteByKey[key] = row
		}
	}
	seen := make(map[string]bool, len(localRows))
	for _, row := range localRows {
		key, ok := reconcilePKKey(row, cuentaCorrientePK)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		if remote, exists := remoteByKey[key]; exists && ccRowsEqual(row, remote) {
			plan.Unchanged++
			continue
		}
		plan.Upserts = append(plan.Upserts, row)
	}
	for key, remote := range remoteByKey {
		if seen[key] {
			continue
		}
		pk := make(map[string]interface{}, len(cuentaCorrientePK))
		for _, column := range cuentaCorrientePK {
			pk[column] = remote[column]
		}
		plan.Deletes = append(plan.Deletes, pk)
	}
	return plan
}

// ccClientDeletesUnsafe: no vaciar un cliente ni borrarle más de la mitad.
func ccClientDeletesUnsafe(localCount, remoteCount, deleteCount int) bool {
	if deleteCount == 0 {
		return false
	}
	if localCount == 0 {
		return true
	}
	if deleteCount <= ccMinClientDeleteGuard {
		return false
	}
	return float64(deleteCount) > ccMaxClientDeleteRatio*float64(remoteCount)
}

// ccSourceLooksPartial: el resumen del ERP vino vacío o con mucho menos que la nube.
func ccSourceLooksPartial(local, remote map[string]supabase.CCClientSummary) bool {
	if len(local) == 0 {
		return true
	}
	var localRows, remoteRows int64
	for _, s := range local {
		localRows += s.Rows
	}
	for _, s := range remote {
		remoteRows += s.Rows
	}
	return remoteRows > 0 && float64(localRows) < 0.5*float64(remoteRows)
}

type ccReconcileResult struct {
	ClientsDiffering int
	ClientsProcessed int
	Upserted         int
	Deleted          int64
	DeletesBlocked   int
	Pending          int
	Examples         []string
}

func (w *CuentaCorrienteWorker) runReconcileAndReport(ctx context.Context) {
	started := w.now()
	result, err := w.runReconcile(ctx)
	if err != nil {
		w.setStatus("cuenta_corriente_reconcile", "error", err.Error())
		w.addLog(fmt.Sprintf("reconcile cuenta corriente: error (%v)", err))
		return
	}
	if result == nil {
		w.setStatus("cuenta_corriente_reconcile", "running", "ciclo omitido")
		return
	}
	w.setStatus("cuenta_corriente_reconcile", "running", "ciclo OK")
	msg := fmt.Sprintf(
		"%sreconcile cuenta corriente: %d cliente(s) distintos, %d procesados, %d fila(s) copiadas, %d borradas, %d cliente(s) con borrado bloqueado, %d pendientes para el próximo ciclo (%s)%s",
		w.dryRunPrefix(), result.ClientsDiffering, result.ClientsProcessed, result.Upserted, result.Deleted,
		result.DeletesBlocked, result.Pending, w.now().Sub(started).Round(time.Second), replicaSuffix(),
	)
	if len(result.Examples) > 0 {
		msg += " ej.: " + strings.Join(result.Examples, "; ")
	}
	w.addLog(msg)
}

func (w *CuentaCorrienteWorker) runReconcile(ctx context.Context) (*ccReconcileResult, error) {
	remoteTable := w.remoteTable()
	exists, err := w.remote.TableExists(ctx, "public", remoteTable)
	if err != nil {
		return nil, err
	}
	if !exists {
		w.addLog(fmt.Sprintf("reconcile cuenta corriente: tabla %s no existe en Supabase", remoteTable))
		return nil, nil
	}
	// Primero la nube y después el ERP (igual que pendientes): lo que el ERP crea
	// en el medio queda como alta y no se borra por error.
	remoteSummary, err := w.remote.SummarizeCuentaCorriente(ctx, "public", remoteTable)
	if err != nil {
		return nil, err
	}
	localSummary, err := w.local.SummarizeCuentaCorriente(ctx, w.sourceSchema, cuentaCorrienteTable)
	if err != nil {
		return nil, err
	}
	if ccSourceLooksPartial(localSummary, remoteSummary) {
		w.addLog(fmt.Sprintf("reconcile cuenta corriente: abortado, el ERP devolvió %d cliente(s), parece una lectura parcial", len(localSummary)))
		return nil, nil
	}

	diffs := diffCCSummaries(localSummary, remoteSummary)
	result := &ccReconcileResult{ClientsDiffering: len(diffs)}
	limit := len(diffs)
	if w.maxClients > 0 && limit > w.maxClients {
		limit = w.maxClients
	}
	deleteBudget := w.maxDeletes
	for _, d := range diffs[:limit] {
		if ctx.Err() != nil {
			break
		}
		clienID, convErr := strconv.ParseInt(strings.TrimSpace(d.ClienID), 10, 64)
		if convErr != nil {
			continue
		}
		upserted, deleted, blocked, clientErr := w.reconcileClient(ctx, remoteTable, clienID, &deleteBudget)
		if clientErr != nil {
			w.addLog(fmt.Sprintf("reconcile cuenta corriente: cliente %d con error (%v)", clienID, clientErr))
			continue
		}
		result.ClientsProcessed++
		result.Upserted += upserted
		result.Deleted += deleted
		if blocked {
			result.DeletesBlocked++
		}
		if len(result.Examples) < 5 {
			result.Examples = append(result.Examples, fmt.Sprintf("cliente %d saldo %.2f→%.2f", clienID, d.Remote.LastSaldo, d.Local.LastSaldo))
		}
	}
	result.Pending = len(diffs) - result.ClientsProcessed
	return result, nil
}

func (w *CuentaCorrienteWorker) reconcileClient(ctx context.Context, remoteTable string, clienID int64, deleteBudget *int) (int, int64, bool, error) {
	remoteRows, err := w.remote.LoadRowsWhereEquals(ctx, "public", remoteTable, "clien_id", clienID, cuentaCorrientePK)
	if err != nil {
		return 0, 0, false, err
	}
	localRows, err := w.local.LoadRowsWhereEquals(ctx, w.sourceSchema, cuentaCorrienteTable, "clien_id", clienID, cuentaCorrientePK)
	if err != nil {
		return 0, 0, false, err
	}
	plan := planCCClient(localRows, remoteRows)
	if !w.dryRun && len(plan.Upserts) > 0 {
		if err = w.remote.UpsertRows(ctx, "public", remoteTable, plan.Upserts, cuentaCorrientePK); err != nil {
			return 0, 0, false, err
		}
	}
	if len(plan.Deletes) == 0 {
		return len(plan.Upserts), 0, false, nil
	}
	if ccClientDeletesUnsafe(len(localRows), len(remoteRows), len(plan.Deletes)) ||
		(w.maxDeletes > 0 && len(plan.Deletes) > *deleteBudget) {
		w.addLog(fmt.Sprintf("reconcile cuenta corriente: cliente %d, borrado bloqueado por guarda (%d de %d filas nube, %d filas ERP)",
			clienID, len(plan.Deletes), len(remoteRows), len(localRows)))
		return len(plan.Upserts), 0, true, nil
	}
	if w.dryRun {
		*deleteBudget -= len(plan.Deletes)
		return len(plan.Upserts), int64(len(plan.Deletes)), false, nil
	}
	deleted, err := w.remote.DeleteRowsByPrimaryKeys(ctx, "public", remoteTable, cuentaCorrientePK, plan.Deletes)
	if err != nil {
		return len(plan.Upserts), 0, false, err
	}
	*deleteBudget -= int(deleted)
	return len(plan.Upserts), deleted, false, nil
}
