package sync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"sycronizafhir/internal/db"
)

// cloudOwnedRowLoader es la capacidad mínima que necesita la guarda: leer las
// filas remotas por clave primaria para comparar el estado en la nube.
type cloudOwnedRowLoader interface {
	LoadRowsByPrimaryKeys(ctx context.Context, schemaName, tableName string, pkColumns []string, pkRows []map[string]interface{}) ([]map[string]interface{}, error)
}

// cloudFieldEnabled interpreta un valor como "habilitado" (alta activa en la
// nube): S/1/true/URL o cualquier texto no vacío distinto de N/0/false.
func cloudFieldEnabled(raw interface{}) bool {
	if isBlankValue(raw) {
		return false
	}
	text := strings.TrimSpace(fmt.Sprintf("%v", raw))
	low := strings.ToLower(text)
	switch low {
	case "n", "0", "false", "no", "f":
		return false
	case "s", "1", "true", "y", "yes", "t":
		return true
	}
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return true
	}
	return len(text) >= 1
}

// preserveCloudOwnedFlags evita que el outbound pise un campo "propiedad de la
// nube" habilitado (S) con un valor local deshabilitado (N/vacío). Muta las
// filas locales in situ y devuelve cuántas celdas preservó.
func preserveCloudOwnedFlags(
	localRows []map[string]interface{},
	remoteRows []map[string]interface{},
	pkColumns []string,
	fields []string,
) int {
	if len(localRows) == 0 || len(remoteRows) == 0 || len(fields) == 0 {
		return 0
	}
	remoteByPK := mapRowsByPK(remoteRows, pkColumns)
	preserved := 0
	for _, local := range localRows {
		key, err := PKKey(local, pkColumns)
		if err != nil {
			continue
		}
		remote, ok := remoteByPK[key]
		if !ok {
			continue
		}
		for _, column := range fields {
			localValue, hasLocal := local[column]
			if !hasLocal {
				continue
			}
			remoteValue, hasRemote := remote[column]
			if !hasRemote {
				continue
			}
			if !cloudFieldEnabled(localValue) && cloudFieldEnabled(remoteValue) {
				local[column] = remoteValue
				preserved++
			}
		}
	}
	return preserved
}

func cloudValuesEqual(a, b interface{}) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return strings.TrimSpace(fmt.Sprintf("%v", a)) == strings.TrimSpace(fmt.Sprintf("%v", b))
}

// preserveCloudAuthoritativeFields copia el valor remoto (incluye 0 numérico)
// sobre el local cuando difieren. Sirve para prod_orden y pendientes.cantidad.
func preserveCloudAuthoritativeFields(
	localRows []map[string]interface{},
	remoteRows []map[string]interface{},
	pkColumns []string,
	fields []string,
) int {
	if len(localRows) == 0 || len(remoteRows) == 0 || len(fields) == 0 {
		return 0
	}
	remoteByPK := mapRowsByPK(remoteRows, pkColumns)
	preserved := 0
	for _, local := range localRows {
		key, err := PKKey(local, pkColumns)
		if err != nil {
			continue
		}
		remote, ok := remoteByPK[key]
		if !ok {
			continue
		}
		for _, column := range fields {
			remoteValue, hasRemote := remote[column]
			if !hasRemote || isBlankValue(remoteValue) {
				continue
			}
			localValue, hasLocal := local[column]
			if hasLocal && cloudValuesEqual(localValue, remoteValue) {
				continue
			}
			local[column] = remoteValue
			preserved++
		}
	}
	return preserved
}

// applyCloudOwnedOutboundGuard carga las filas remotas por PK y preserva los
// campos propiedad de la nube. Si falla la lectura remota, no bloquea el upsert.
func applyCloudOwnedOutboundGuard(
	ctx context.Context,
	loader cloudOwnedRowLoader,
	remoteSchema, remoteTable string,
	pkColumns []string,
	rows []map[string]interface{},
	fields []string,
) (int, error) {
	if loader == nil || len(rows) == 0 || len(pkColumns) == 0 || len(fields) == 0 {
		return 0, nil
	}
	pkOnly := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		one := make(map[string]interface{}, len(pkColumns))
		complete := true
		for _, column := range pkColumns {
			value, ok := row[column]
			if !ok || value == nil {
				complete = false
				break
			}
			one[column] = value
		}
		if complete {
			pkOnly = append(pkOnly, one)
		}
	}
	if len(pkOnly) == 0 {
		return 0, nil
	}
	remoteRows, err := loader.LoadRowsByPrimaryKeys(ctx, remoteSchema, remoteTable, pkColumns, pkOnly)
	if err != nil {
		return 0, err
	}
	return preserveCloudOwnedFlags(rows, remoteRows, pkColumns, fields), nil
}

// applyCloudAuthoritativeOutboundGuard carga filas remotas y fuerza el valor nube.
func applyCloudAuthoritativeOutboundGuard(
	ctx context.Context,
	loader cloudOwnedRowLoader,
	remoteSchema, remoteTable string,
	pkColumns []string,
	rows []map[string]interface{},
	fields []string,
) (int, error) {
	if loader == nil || len(rows) == 0 || len(pkColumns) == 0 || len(fields) == 0 {
		return 0, nil
	}
	pkOnly := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		one := make(map[string]interface{}, len(pkColumns))
		complete := true
		for _, column := range pkColumns {
			value, ok := row[column]
			if !ok || value == nil {
				complete = false
				break
			}
			one[column] = value
		}
		if complete {
			pkOnly = append(pkOnly, one)
		}
	}
	if len(pkOnly) == 0 {
		return 0, nil
	}
	remoteRows, err := loader.LoadRowsByPrimaryKeys(ctx, remoteSchema, remoteTable, pkColumns, pkOnly)
	if err != nil {
		return 0, err
	}
	return preserveCloudAuthoritativeFields(rows, remoteRows, pkColumns, fields), nil
}

// modifiedAtStampMeta interpreta fecha_modificacion (+ hora_modificacion si
// viene en la fila) como hora de pared, igual en ERP y Supabase.
var modifiedAtStampMeta = db.TableModifiedAtMeta{FechaIsDate: false, HasHoraModificacion: true}

// rowModifiedAtSecond devuelve el sello de modificación truncado al segundo
// (Supabase guarda sin milisegundos, el ERP con milisegundos).
func rowModifiedAtSecond(row map[string]interface{}) (time.Time, bool) {
	if row == nil {
		return time.Time{}, false
	}
	at, ok := db.RowModifiedAt(row, modifiedAtStampMeta)
	if !ok {
		return time.Time{}, false
	}
	return at.Truncate(time.Second), true
}

// cloudRowIsNewer: la fila nube gana si tiene sello y es más nueva o del mismo
// segundo que la local (misma regla que el inbound de pendientes). Si la nube
// no tiene sello, gana el ERP.
func cloudRowIsNewer(remote, local map[string]interface{}) bool {
	remoteAt, remoteOK := rowModifiedAtSecond(remote)
	if !remoteOK {
		return false
	}
	localAt, localOK := rowModifiedAtSecond(local)
	if !localOK {
		return true
	}
	return !remoteAt.Before(localAt)
}

// preserveCloudNewerFields: "gana el cambio más nuevo". Si la fila nube es más
// nueva que la local, copia sus valores de `fields` y también su sello
// fecha/hora_modificacion, para que el upsert no haga retroceder el sello y el
// inbound siga viendo el cambio de tienda pendiente. Si el ERP es más nuevo, la
// fila local se manda tal cual.
func preserveCloudNewerFields(
	localRows []map[string]interface{},
	remoteRows []map[string]interface{},
	pkColumns []string,
	fields []string,
) int {
	if len(localRows) == 0 || len(remoteRows) == 0 || len(fields) == 0 {
		return 0
	}
	remoteByPK := mapRowsByPK(remoteRows, pkColumns)
	preserved := 0
	for _, local := range localRows {
		key, err := PKKey(local, pkColumns)
		if err != nil {
			continue
		}
		remote, ok := remoteByPK[key]
		if !ok || !cloudRowIsNewer(remote, local) {
			continue
		}
		changed := false
		for _, column := range fields {
			remoteValue, hasRemote := remote[column]
			if !hasRemote || isBlankValue(remoteValue) {
				continue
			}
			if localValue, hasLocal := local[column]; hasLocal && cloudValuesEqual(localValue, remoteValue) {
				continue
			}
			local[column] = remoteValue
			preserved++
			changed = true
		}
		if changed {
			for _, stamp := range []string{"fecha_modificacion", "hora_modificacion"} {
				if value, has := remote[stamp]; has {
					if _, hasLocal := local[stamp]; hasLocal {
						local[stamp] = value
					}
				}
			}
		}
	}
	return preserved
}

// applyCloudNewerWinsOutboundGuard carga filas remotas y aplica "gana el más nuevo".
func applyCloudNewerWinsOutboundGuard(
	ctx context.Context,
	loader cloudOwnedRowLoader,
	remoteSchema, remoteTable string,
	pkColumns []string,
	rows []map[string]interface{},
	fields []string,
) (int, error) {
	if loader == nil || len(rows) == 0 || len(pkColumns) == 0 || len(fields) == 0 {
		return 0, nil
	}
	pkOnly := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		one := make(map[string]interface{}, len(pkColumns))
		complete := true
		for _, column := range pkColumns {
			value, ok := row[column]
			if !ok || value == nil {
				complete = false
				break
			}
			one[column] = value
		}
		if complete {
			pkOnly = append(pkOnly, one)
		}
	}
	if len(pkOnly) == 0 {
		return 0, nil
	}
	remoteRows, err := loader.LoadRowsByPrimaryKeys(ctx, remoteSchema, remoteTable, pkColumns, pkOnly)
	if err != nil {
		return 0, err
	}
	return preserveCloudNewerFields(rows, remoteRows, pkColumns, fields), nil
}
