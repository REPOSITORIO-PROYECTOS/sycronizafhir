package sync

import (
	"context"
	"testing"
)

var pendPK = []string{"ped_id", "prod_id"}

func TestPreserveCloudNewerFieldsNubeMasNuevaGanaYConservaSello(t *testing.T) {
	local := []map[string]interface{}{{
		"ped_id": "0000-00000001", "prod_id": "00100001", "cantidad": "5.00",
		"fecha_modificacion": "2026-11-20", "hora_modificacion": "09:00:00",
	}}
	remote := []map[string]interface{}{{
		"ped_id": "0000-00000001", "prod_id": "00100001", "cantidad": "2.00",
		"fecha_modificacion": "2026-11-27", "hora_modificacion": "20:27:00",
	}}
	n := preserveCloudNewerFields(local, remote, pendPK, []string{"cantidad"})
	if n != 1 || local[0]["cantidad"] != "2.00" {
		t.Fatalf("nube más nueva debe ganar: n=%d cantidad=%v", n, local[0]["cantidad"])
	}
	if local[0]["fecha_modificacion"] != "2026-11-27" || local[0]["hora_modificacion"] != "20:27:00" {
		t.Fatalf("debe conservar el sello nube para que el inbound lo vea, got %v %v",
			local[0]["fecha_modificacion"], local[0]["hora_modificacion"])
	}
}

func TestPreserveCloudNewerFieldsERPMasNuevoGana(t *testing.T) {
	local := []map[string]interface{}{{
		"ped_id": "0000-00000001", "prod_id": "00100001", "cantidad": "1.00",
		"fecha_modificacion": "2026-11-28", "hora_modificacion": "10:00:00",
	}}
	remote := []map[string]interface{}{{
		"ped_id": "0000-00000001", "prod_id": "00100001", "cantidad": "3.00",
		"fecha_modificacion": "2026-11-27", "hora_modificacion": "20:27:00",
	}}
	if n := preserveCloudNewerFields(local, remote, pendPK, []string{"cantidad"}); n != 0 {
		t.Fatalf("ERP más nuevo no debe preservar nube, n=%d", n)
	}
	if local[0]["cantidad"] != "1.00" || local[0]["fecha_modificacion"] != "2026-11-28" {
		t.Fatalf("debe mandarse la fila del ERP tal cual, got %v", local[0])
	}
}

func TestPreserveCloudNewerFieldsNubeSinSelloGanaERP(t *testing.T) {
	local := []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "1.00",
		"fecha_modificacion": nil, "hora_modificacion": nil,
	}}
	remote := []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "7.00",
		"fecha_modificacion": nil, "hora_modificacion": nil,
	}}
	if n := preserveCloudNewerFields(local, remote, pendPK, []string{"cantidad"}); n != 0 || local[0]["cantidad"] != "1.00" {
		t.Fatalf("sin sello nube gana el ERP: n=%d cantidad=%v", n, local[0]["cantidad"])
	}
}

func TestPreserveCloudNewerFieldsMismoSegundoGanaNubeComoInbound(t *testing.T) {
	local := []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "4.00",
		"fecha_modificacion": "2026-11-27", "hora_modificacion": "20:27:00.734",
	}}
	remote := []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "0.00",
		"fecha_modificacion": "2026-11-27", "hora_modificacion": "20:27:00",
	}}
	if n := preserveCloudNewerFields(local, remote, pendPK, []string{"cantidad"}); n != 1 || local[0]["cantidad"] != "0.00" {
		t.Fatalf("mismo segundo: gana nube (incluye 0), n=%d cantidad=%v", n, local[0]["cantidad"])
	}
}

type fakeRowLoader struct{ rows []map[string]interface{} }

func (f fakeRowLoader) LoadRowsByPrimaryKeys(_ context.Context, _, _ string, _ []string, _ []map[string]interface{}) ([]map[string]interface{}, error) {
	return f.rows, nil
}

func TestApplyCloudNewerWinsOutboundGuard(t *testing.T) {
	rows := []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "4.00",
		"fecha_modificacion": "2026-11-01", "hora_modificacion": "08:00:00",
	}}
	loader := fakeRowLoader{rows: []map[string]interface{}{{
		"ped_id": "A", "prod_id": "B", "cantidad": "2.00",
		"fecha_modificacion": "2026-11-27", "hora_modificacion": "20:00:00",
	}}}
	n, err := applyCloudNewerWinsOutboundGuard(context.Background(), loader, "public", "pendientes", pendPK, rows, []string{"cantidad"})
	if err != nil || n != 1 || rows[0]["cantidad"] != "2.00" {
		t.Fatalf("guard: n=%d err=%v cantidad=%v", n, err, rows[0]["cantidad"])
	}
}
