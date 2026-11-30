package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRemovedCoreTables(t *testing.T) {
	removed := RemovedCoreTables([]string{"clientes"})
	if len(removed) != 4 {
		t.Fatalf("removed=%v want [productos productos_depositos rubro subrubro]", removed)
	}
	if got := RemovedCoreTables([]string{"clientes", "productos", "productos_depositos", "rubro", "subrubro", "otra"}); len(got) != 0 {
		t.Fatalf("con todas las core presentes no debe reportar removidas, got %v", got)
	}
}

func TestHasEnabledTables(t *testing.T) {
	if HasEnabledTables([]string{"", "  "}) {
		t.Fatal("set solo con vacíos no debe contar como habilitado")
	}
	if !HasEnabledTables([]string{"clientes"}) {
		t.Fatal("clientes debe contar como habilitado")
	}
}

func TestDefaultCloudOwnedFieldsProtegeClientesWeb(t *testing.T) {
	cfg := DefaultSyncTablesConfig()
	fields := cfg.CloudOwnedFieldsFor("clientes")
	want := map[string]bool{
		"web": true, "clien_celular": true, "celular": true,
		"clien_cp": true, "cp": true, "coordenadas": true,
	}
	got := map[string]bool{}
	for _, f := range fields {
		got[f] = true
	}
	for name := range want {
		if !got[name] {
			t.Fatalf("clientes debe proteger %s por defecto, got %v", name, fields)
		}
	}
	if cfg.CloudOwnedFieldsFor("productos") != nil {
		t.Fatalf("productos no debe tener cloud-owned flags por defecto")
	}
	auth := cfg.CloudAuthoritativeFieldsFor("productos")
	if len(auth) != 1 || auth[0] != "prod_orden" {
		t.Fatalf("productos authoritative want [prod_orden], got %v", auth)
	}
	pagina := cfg.CloudAuthoritativeFieldsFor("pedido_pagina")
	if len(pagina) < 1 {
		t.Fatal("pedido_pagina debe declarar columnas nube por defecto")
	}
	cliAuth := cfg.CloudAuthoritativeFieldsFor("clientes")
	if len(cliAuth) < 1 {
		t.Fatal("clientes debe declarar columnas nube autoritativas por defecto")
	}
	if pendAuth := cfg.CloudAuthoritativeFieldsFor("pendientes"); len(pendAuth) != 0 {
		t.Fatalf("pendientes ya no es autoritativa nube, got %v", pendAuth)
	}
	pendNewer := cfg.CloudNewerWinsFieldsFor("pendientes")
	if len(pendNewer) != 1 || pendNewer[0] != "cantidad" {
		t.Fatalf("pendientes newer-wins want [cantidad], got %v", pendNewer)
	}
}

func TestNormalizeCloudOwnedFieldsDropVacios(t *testing.T) {
	in := map[string][]string{
		"clientes": {"web", "", " "},
		"  ":       {"x"},
		"vacia":    {""},
	}
	out := normalizeCloudOwnedFields(in)
	if len(out["clientes"]) != 1 || out["clientes"][0] != "web" {
		t.Fatalf("clientes normalizado inesperado: %v", out["clientes"])
	}
	if _, ok := out["vacia"]; ok {
		t.Fatal("tabla con solo campos vacíos debe descartarse")
	}
	if _, ok := out[""]; ok {
		t.Fatal("nombre de tabla vacío debe descartarse")
	}
}

func TestLoadSyncTablesConfigPendientesCantidadGanaElMasNuevoEnJSONViejo(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	cfgDir := filepath.Join(tempDir, "sycronizafhir")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Como SERVIDOR: ya hay cloud_authoritative_fields, pero sin pendientes.
	payload := []byte(`{
		"enabled_tables": ["pendientes", "productos"],
		"cloud_authoritative_fields": {
			"productos": ["prod_orden"]
		}
	}`)
	if err := os.WriteFile(filepath.Join(cfgDir, "sync-tables.json"), payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadSyncTablesConfig()
	if err != nil {
		t.Fatalf("LoadSyncTablesConfig: %v", err)
	}
	if got := cfg.CloudAuthoritativeFieldsFor("pendientes"); len(got) != 0 {
		t.Fatalf("pendientes no debe ser autoritativa nube, got %v", got)
	}
	newer := cfg.CloudNewerWinsFieldsFor("pendientes")
	if len(newer) != 1 || newer[0] != "cantidad" {
		t.Fatalf("pendientes newer-wins want [cantidad], got %v", newer)
	}
	prod := cfg.CloudAuthoritativeFieldsFor("productos")
	if len(prod) != 1 || prod[0] != "prod_orden" {
		t.Fatalf("productos no debe perder prod_orden, got %v", prod)
	}
}

func TestLoadSyncTablesConfigPendientesVacioNoVuelveAutoritativa(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	cfgDir := filepath.Join(tempDir, "sycronizafhir")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	payload := []byte(`{
		"enabled_tables": ["pendientes"],
		"cloud_authoritative_fields": {
			"pendientes": []
		}
	}`)
	if err := os.WriteFile(filepath.Join(cfgDir, "sync-tables.json"), payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadSyncTablesConfig()
	if err != nil {
		t.Fatalf("LoadSyncTablesConfig: %v", err)
	}
	if got := cfg.CloudAuthoritativeFieldsFor("pendientes"); len(got) != 0 {
		t.Fatalf("pendientes:[] no debe heredar cantidad autoritativa, got %v", got)
	}
	if newer := cfg.CloudNewerWinsFieldsFor("pendientes"); len(newer) != 1 || newer[0] != "cantidad" {
		t.Fatalf("pendientes newer-wins want [cantidad], got %v", newer)
	}
}

func TestLoadSyncTablesConfigDefaultsAutoSyncForLegacyFile(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	cfgDir := filepath.Join(tempDir, "sycronizafhir")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	payload := []byte(`{"enabled_tables":["clientes","rubro","subrubro"]}`)
	if err := os.WriteFile(filepath.Join(cfgDir, "sync-tables.json"), payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadSyncTablesConfig()
	if err != nil {
		t.Fatalf("LoadSyncTablesConfig: %v", err)
	}
	if !cfg.AutoSyncOnAudit {
		t.Fatal("auto_sync_on_audit ausente debe heredar true")
	}
	if cfg.AutoAuditIntervalHours != 6 {
		t.Fatalf("AutoAuditIntervalHours=%d want 6", cfg.AutoAuditIntervalHours)
	}
}

func TestLoadSyncTablesConfigStripsUTF8BOM(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	cfgDir := filepath.Join(tempDir, "sycronizafhir")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"enabled_tables":["clientes","productos","productos_depositos","pedidos","pedidos_d","rubro","subrubro"]}`)...)
	if err := os.WriteFile(filepath.Join(cfgDir, "sync-tables.json"), payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadSyncTablesConfig()
	if err != nil {
		t.Fatalf("LoadSyncTablesConfig con BOM debe parsear: %v", err)
	}
	if !cfg.IsEnabled("pedidos") {
		t.Fatal("pedidos debe quedar habilitado tras strip BOM")
	}
}

func TestStripUTF8BOM(t *testing.T) {
	plain := []byte(`{"a":1}`)
	if got := stripUTF8BOM(plain); string(got) != string(plain) {
		t.Fatalf("sin BOM no debe cambiar, got %q", got)
	}
	with := append([]byte{0xEF, 0xBB, 0xBF}, plain...)
	if got := stripUTF8BOM(with); string(got) != string(plain) {
		t.Fatalf("con BOM debe quitar prefijo, got %q", got)
	}
}

// setTestConfigDir apunta os.UserConfigDir a dir en Windows (APPDATA) y en
// Linux/macOS (XDG_CONFIG_HOME / HOME), para que los tests lean el JSON de prueba.
func setTestConfigDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
}

func TestLoadSyncTablesConfigJSONServidorConPendientesAutoritativaGanaElMasNuevo(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	cfgDir := filepath.Join(tempDir, "sycronizafhir")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// JSON grabado por versiones <= 1.6.27: pendientes.cantidad autoritativa nube.
	payload := []byte(`{
		"enabled_tables": ["pendientes", "productos"],
		"cloud_authoritative_fields": {
			"productos": ["prod_orden"],
			"pendientes": ["cantidad"]
		}
	}`)
	if err := os.WriteFile(filepath.Join(cfgDir, "sync-tables.json"), payload, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := LoadSyncTablesConfig()
	if err != nil {
		t.Fatalf("LoadSyncTablesConfig: %v", err)
	}
	if got := cfg.CloudAuthoritativeFieldsFor("pendientes"); len(got) != 0 {
		t.Fatalf("la regla 'gana el más nuevo' debe reemplazar la autoritativa, got %v", got)
	}
	if newer := cfg.CloudNewerWinsFieldsFor("pendientes"); len(newer) != 1 || newer[0] != "cantidad" {
		t.Fatalf("pendientes newer-wins want [cantidad], got %v", newer)
	}
	if prod := cfg.CloudAuthoritativeFieldsFor("productos"); len(prod) != 1 || prod[0] != "prod_orden" {
		t.Fatalf("productos no debe perder prod_orden, got %v", prod)
	}
}

func TestSaveSyncTablesConfigPersisteNewerWins(t *testing.T) {
	tempDir := t.TempDir()
	setTestConfigDir(t, tempDir)

	if err := SaveSyncTablesConfig(DefaultSyncTablesConfig()); err != nil {
		t.Fatalf("SaveSyncTablesConfig: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(tempDir, "sycronizafhir", "sync-tables.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var saved SyncTablesConfig
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if newer := saved.CloudNewerWinsFields["pendientes"]; len(newer) != 1 || newer[0] != "cantidad" {
		t.Fatalf("cloud_newer_wins_fields.pendientes want [cantidad], got %v", newer)
	}
	if _, ok := saved.CloudAuthoritativeFields["pendientes"]; ok {
		t.Fatal("pendientes no debe quedar en cloud_authoritative_fields")
	}
}
