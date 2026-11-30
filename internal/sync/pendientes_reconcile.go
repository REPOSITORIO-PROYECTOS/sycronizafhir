package sync

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"sycronizafhir/internal/config"
	"sycronizafhir/internal/db"
	"sycronizafhir/internal/monitor"
	"sycronizafhir/internal/supabase"
)

// Reconcile completo de `pendientes` ERP (Mica) → Supabase.
//
// El outbound incremental solo manda filas con fecha_modificacion posterior al
// checkpoint, y el ERP sella fecha_modificacion al crear el pendiente pero no al
// entregarlo (baja cantidad o borra la fila). Resultado: la réplica conservaba
// pendientes viejos ya entregados. Este worker compara la tabla completa (es
// chica) y:
//   - copia a Supabase los valores del ERP (incluido su propio sello
//     fecha/hora_modificacion: nunca la hora actual, para no disparar el inbound);
//   - salvo que la fila de Supabase tenga un cambio de tienda más nuevo que el
//     inbound todavía no procesó;
//   - borra de Supabase las filas que ya no existen en el ERP.

const pendientesReconcileTable = "pendientes"

const pendientesReconcileChunk = 1000

// Si el plan quiere borrar más de esta fracción de la réplica (y más de
// pendientesReconcileMinDeleteGuard filas), no borra: probable lectura parcial
// del ERP o PK con formato distinto. Queda en el log para revisar a mano.
const pendientesReconcileMaxDeleteRatio = 0.5
const pendientesReconcileMinDeleteGuard = 50

// Espera antes del primer ciclo: deja correr primero al inbound de pendientes.
const pendientesReconcileStartDelay = 2 * time.Minute

type pendientesReconcileLocal interface {
	ListSyncTables(ctx context.Context, schemaName string, excludeTables []string) ([]db.SyncTable, error)
	LoadTableRowsChunk(ctx context.Context, schemaName, tableName string, offset, limit int, orderBy []string) ([]map[string]interface{}, error)
}

type pendientesReconcileRemote interface {
	TableExists(ctx context.Context, schemaName, tableName string) (bool, error)
	LoadAllRows(ctx context.Context, schemaName, tableName string, orderBy []string) ([]map[string]interface{}, error)
	LoadRowsByPrimaryKeys(ctx context.Context, schemaName, tableName string, pkColumns []string, pkRows []map[string]interface{}) ([]map[string]interface{}, error)
	UpsertRows(ctx context.Context, schemaName, tableName string, rows []map[string]interface{}, conflictColumns []string) error
	DeleteRowsByPrimaryKeys(ctx context.Context, schemaName, tableName string, pkColumns []string, pkRows []map[string]interface{}) (int64, error)
}

type pendientesReconcileState interface {
	GetStateValue(ctx context.Context, key string) (string, bool, error)
}

// pendientesReconcilePlan es el resultado puro de comparar ERP vs nube.
type pendientesReconcilePlan struct {
	Inserts   []map[string]interface{}
	Updates   []map[string]interface{}
	Deletes   []map[string]interface{} // solo columnas PK
	Protected int                      // cambio de tienda pendiente de inbound
	Unchanged int
	// remoteByKey guarda la fila nube vista al planear (para re-chequear antes del upsert).
	remoteByKey map[string]map[string]interface{}
}

type pendientesReconcileResult struct {
	Inserted       int
	Updated        int
	Deleted        int64
	Protected      int
	Unchanged      int
	SkippedRace    int
	DeletesBlocked bool
}

// reconcilePKKey arma la clave con valores sin espacios de relleno (char(n) del
// ERP vs réplica) para no confundir filas iguales.
func reconcilePKKey(row map[string]interface{}, pkColumns []string) (string, bool) {
	if len(pkColumns) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(pkColumns))
	for _, column := range pkColumns {
		value, ok := row[column]
		if !ok || isBlankValue(value) {
			return "", false
		}
		parts = append(parts, column+"="+strings.TrimSpace(reconcileText(value)))
	}
	return strings.Join(parts, "|"), true
}

func reconcileText(value interface{}) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		return string(typed)
	case time.Time:
		if typed.Hour() == 0 && typed.Minute() == 0 && typed.Second() == 0 && typed.Nanosecond() == 0 {
			return typed.Format("2006-01-02")
		}
		return typed.Format("2006-01-02T15:04:05")
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// reconcileValuesEqual compara valores ERP vs nube tolerando tipos distintos
// (numeric como pgtype.Numeric o texto, char con relleno, fechas).
func reconcileValuesEqual(a, b interface{}) bool {
	blankA, blankB := isBlankValue(a), isBlankValue(b)
	if blankA || blankB {
		return blankA == blankB
	}
	if ta, ok := a.(time.Time); ok {
		if tb, ok := b.(time.Time); ok {
			return ta.Equal(tb)
		}
	}
	fa, okA := pendienteCantidad(a)
	fb, okB := pendienteCantidad(b)
	if okA && okB {
		return math.Abs(fa-fb) < 1e-9
	}
	return strings.TrimSpace(reconcileText(a)) == strings.TrimSpace(reconcileText(b))
}

// reconcileRowsEqual compara las columnas del ERP que también existen en la nube.
func reconcileRowsEqual(local, remote map[string]interface{}) bool {
	for column, localValue := range local {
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

// cloudChangePendingInbound: la fila nube tiene un cambio de tienda más nuevo
// que el ERP y el inbound todavía no lo procesó (su sello es posterior al
// checkpoint del inbound menos el margen). Sin checkpoint, se protege todo
// cambio nube más nuevo.
func cloudChangePendingInbound(
	remote, local map[string]interface{},
	inboundCheckpoint time.Time,
	hasCheckpoint bool,
) bool {
	if !cloudRowIsNewer(remote, local) {
		return false
	}
	if !hasCheckpoint {
		return true
	}
	remoteAt, ok := rowModifiedAtSecond(remote)
	if !ok {
		return false
	}
	seenUntil := db.ERPWallClock(inboundCheckpoint).Add(-inboundPendientesLookback).Truncate(time.Second)
	return remoteAt.After(seenUntil)
}

func planPendientesReconcile(
	localRows, remoteRows []map[string]interface{},
	pkColumns []string,
	inboundCheckpoint time.Time,
	hasCheckpoint bool,
) pendientesReconcilePlan {
	plan := pendientesReconcilePlan{remoteByKey: make(map[string]map[string]interface{}, len(remoteRows))}
	for _, remote := range remoteRows {
		if key, ok := reconcilePKKey(remote, pkColumns); ok {
			plan.remoteByKey[key] = remote
		}
	}

	seenLocal := make(map[string]bool, len(localRows))
	for _, local := range localRows {
		key, ok := reconcilePKKey(local, pkColumns)
		if !ok || seenLocal[key] {
			continue
		}
		seenLocal[key] = true
		remote, exists := plan.remoteByKey[key]
		if !exists {
			plan.Inserts = append(plan.Inserts, local)
			continue
		}
		if reconcileRowsEqual(local, remote) {
			plan.Unchanged++
			continue
		}
		if cloudChangePendingInbound(remote, local, inboundCheckpoint, hasCheckpoint) {
			plan.Protected++
			continue
		}
		plan.Updates = append(plan.Updates, local)
	}

	for key, remote := range plan.remoteByKey {
		if seenLocal[key] {
			continue
		}
		pkOnly := make(map[string]interface{}, len(pkColumns))
		for _, column := range pkColumns {
			pkOnly[column] = remote[column]
		}
		plan.Deletes = append(plan.Deletes, pkOnly)
	}
	return plan
}

// deletesLookUnsafe: no borrar si el ERP vino vacío o si el plan borraría más
// de la mitad de la réplica.
func deletesLookUnsafe(localCount, remoteCount, deleteCount int) bool {
	if deleteCount == 0 {
		return false
	}
	if localCount == 0 {
		return true
	}
	if deleteCount <= pendientesReconcileMinDeleteGuard {
		return false
	}
	return float64(deleteCount) > pendientesReconcileMaxDeleteRatio*float64(remoteCount)
}

// PendientesReconcileWorker corre el reconcile cada N minutos.
type PendientesReconcileWorker struct {
	local        pendientesReconcileLocal
	remote       pendientesReconcileRemote
	state        pendientesReconcileState
	sourceSchema string
	interval     time.Duration
	runtime      *monitor.Runtime
	loadSyncCfg  func() (config.SyncTablesConfig, error)
}

func NewPendientesReconcileWorker(
	localPG *db.LocalPG,
	remotePG *supabase.PGClient,
	queue *db.QueueSQLite,
	cfg config.Config,
	runtime *monitor.Runtime,
) *PendientesReconcileWorker {
	return &PendientesReconcileWorker{
		local:        localPG,
		remote:       remotePG,
		state:        queue,
		sourceSchema: cfg.SourceSchema,
		interval:     cfg.PendientesReconcileInterval,
		runtime:      runtime,
		loadSyncCfg:  config.LoadSyncTablesConfig,
	}
}

func (w *PendientesReconcileWorker) addLog(message string) {
	if w.runtime != nil {
		w.runtime.AddLog(message)
	}
}

func (w *PendientesReconcileWorker) setStatus(status, message string) {
	if w.runtime != nil {
		w.runtime.SetComponentStatus("reconcile_pendientes", status, message)
	}
}

func (w *PendientesReconcileWorker) Run(ctx context.Context) {
	if w.interval <= 0 {
		w.setStatus("disabled", "PENDIENTES_RECONCILE_MINUTES=0")
		w.addLog("reconcile pendientes: deshabilitado (PENDIENTES_RECONCILE_MINUTES=0)")
		return
	}
	w.setStatus("running", "worker iniciado")

	select {
	case <-ctx.Done():
		return
	case <-time.After(pendientesReconcileStartDelay):
	}

	w.runAndReport(ctx)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.runAndReport(ctx)
		}
	}
}

func (w *PendientesReconcileWorker) runAndReport(ctx context.Context) {
	result, err := w.runCycle(ctx)
	if err != nil {
		log.Printf("reconcile pendientes cycle failed: %v", err)
		w.setStatus("error", err.Error())
		w.addLog(fmt.Sprintf("reconcile pendientes: error (%v)", err))
		return
	}
	if result == nil {
		w.setStatus("running", "ciclo OK (tabla no habilitada)")
		return
	}
	w.setStatus("running", "ciclo OK")
	w.addLog(fmt.Sprintf(
		"reconcile pendientes: %d alta(s), %d actualizada(s), %d borrada(s), %d protegida(s) por cambio de tienda, %d sin cambios, %d salteada(s) por carrera%s",
		result.Inserted, result.Updated, result.Deleted, result.Protected, result.Unchanged, result.SkippedRace,
		blockedSuffix(result.DeletesBlocked),
	))
}

func blockedSuffix(blocked bool) string {
	if blocked {
		return " (borrado bloqueado por guarda: revisar)"
	}
	return ""
}

func (w *PendientesReconcileWorker) inboundCheckpoint(ctx context.Context) (time.Time, bool) {
	if w.state == nil {
		return time.Time{}, false
	}
	raw, exists, err := w.state.GetStateValue(ctx, inboundPendientesStateKey)
	if err != nil || !exists || strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func (w *PendientesReconcileWorker) loadLocalRows(ctx context.Context, tableName string, pkColumns []string) ([]map[string]interface{}, error) {
	all := make([]map[string]interface{}, 0)
	for offset := 0; ; offset += pendientesReconcileChunk {
		chunk, err := w.local.LoadTableRowsChunk(ctx, w.sourceSchema, tableName, offset, pendientesReconcileChunk, pkColumns)
		if err != nil {
			return nil, err
		}
		all = append(all, chunk...)
		if len(chunk) < pendientesReconcileChunk {
			return all, nil
		}
	}
}

// dropRacedUpdates vuelve a leer en la nube las filas a actualizar y descarta
// las que cambiaron desde el snapshot (p. ej. el cliente editó en la tienda
// mientras corría el ciclo): se resuelven en el próximo ciclo.
func (w *PendientesReconcileWorker) dropRacedUpdates(
	ctx context.Context,
	remoteTable string,
	pkColumns []string,
	plan pendientesReconcilePlan,
) ([]map[string]interface{}, int, error) {
	if len(plan.Updates) == 0 {
		return nil, 0, nil
	}
	pkRows := make([]map[string]interface{}, 0, len(plan.Updates))
	for _, row := range plan.Updates {
		pkOnly := make(map[string]interface{}, len(pkColumns))
		for _, column := range pkColumns {
			pkOnly[column] = row[column]
		}
		pkRows = append(pkRows, pkOnly)
	}
	fresh, err := w.remote.LoadRowsByPrimaryKeys(ctx, "public", remoteTable, pkColumns, pkRows)
	if err != nil {
		return nil, 0, err
	}
	freshByKey := make(map[string]map[string]interface{}, len(fresh))
	for _, row := range fresh {
		if key, ok := reconcilePKKey(row, pkColumns); ok {
			freshByKey[key] = row
		}
	}
	keep := make([]map[string]interface{}, 0, len(plan.Updates))
	raced := 0
	for _, row := range plan.Updates {
		key, _ := reconcilePKKey(row, pkColumns)
		before := plan.remoteByKey[key]
		now, ok := freshByKey[key]
		if !ok || !sameModifiedStamp(before, now) {
			raced++
			continue
		}
		keep = append(keep, row)
	}
	return keep, raced, nil
}

func sameModifiedStamp(a, b map[string]interface{}) bool {
	return reconcileValuesEqual(a["fecha_modificacion"], b["fecha_modificacion"]) &&
		reconcileValuesEqual(a["hora_modificacion"], b["hora_modificacion"]) &&
		reconcileValuesEqual(a["cantidad"], b["cantidad"])
}

// runCycle devuelve nil, nil si `pendientes` no está habilitada o no existe.
func (w *PendientesReconcileWorker) runCycle(ctx context.Context) (*pendientesReconcileResult, error) {
	syncCfg, err := w.loadSyncCfg()
	if err != nil {
		return nil, err
	}
	if !syncCfg.IsEnabled(pendientesReconcileTable) {
		return nil, nil
	}

	tables, err := w.local.ListSyncTables(ctx, w.sourceSchema, nil)
	if err != nil {
		return nil, err
	}
	var table db.SyncTable
	for _, candidate := range tables {
		if candidate.Name == pendientesReconcileTable {
			table = candidate
			break
		}
	}
	if table.Name == "" || len(table.PrimaryKeys) == 0 {
		w.addLog("reconcile pendientes: tabla pendientes sin PK o ausente en Mica")
		return nil, nil
	}
	remoteTable := syncCfg.ResolveRemoteTable(table.Name)
	exists, err := w.remote.TableExists(ctx, "public", remoteTable)
	if err != nil {
		return nil, err
	}
	if !exists {
		w.addLog(fmt.Sprintf("reconcile pendientes: tabla %s no existe en Supabase", remoteTable))
		return nil, nil
	}

	// Primero la nube y después el ERP: una fila que el ERP crea en el medio
	// queda como alta (no se borra por error) y una que el ERP borra en el medio
	// queda como baja.
	remoteRows, err := w.remote.LoadAllRows(ctx, "public", remoteTable, table.PrimaryKeys)
	if err != nil {
		return nil, err
	}
	localRows, err := w.loadLocalRows(ctx, table.Name, table.PrimaryKeys)
	if err != nil {
		return nil, err
	}

	checkpoint, hasCheckpoint := w.inboundCheckpoint(ctx)
	plan := planPendientesReconcile(localRows, remoteRows, table.PrimaryKeys, checkpoint, hasCheckpoint)

	result := &pendientesReconcileResult{Protected: plan.Protected, Unchanged: plan.Unchanged}

	updates, raced, err := w.dropRacedUpdates(ctx, remoteTable, table.PrimaryKeys, plan)
	if err != nil {
		return nil, err
	}
	result.SkippedRace = raced

	upserts := make([]map[string]interface{}, 0, len(plan.Inserts)+len(updates))
	upserts = append(upserts, plan.Inserts...)
	upserts = append(upserts, updates...)
	if len(upserts) > 0 {
		if err = w.remote.UpsertRows(ctx, "public", remoteTable, upserts, table.PrimaryKeys); err != nil {
			return nil, err
		}
	}
	result.Inserted = len(plan.Inserts)
	result.Updated = len(updates)

	if deletesLookUnsafe(len(localRows), len(remoteRows), len(plan.Deletes)) {
		result.DeletesBlocked = true
		log.Printf("reconcile pendientes: borrado bloqueado (%d de %d filas nube, %d filas ERP)", len(plan.Deletes), len(remoteRows), len(localRows))
		return result, nil
	}
	if len(plan.Deletes) > 0 {
		deleted, delErr := w.remote.DeleteRowsByPrimaryKeys(ctx, "public", remoteTable, table.PrimaryKeys, plan.Deletes)
		if delErr != nil {
			return result, delErr
		}
		result.Deleted = deleted
	}
	return result, nil
}
