package config

import "testing"

func TestReadNonNegativeIntWithDefault(t *testing.T) {
	const key = "PENDIENTES_RECONCILE_MINUTES"
	t.Setenv(key, "")
	if v, err := readNonNegativeIntWithDefault(key, 15); err != nil || v != 15 {
		t.Fatalf("vacío debe usar default 15, got %d %v", v, err)
	}
	t.Setenv(key, "0")
	if v, err := readNonNegativeIntWithDefault(key, 15); err != nil || v != 0 {
		t.Fatalf("0 debe aceptarse (deshabilita), got %d %v", v, err)
	}
	t.Setenv(key, "30")
	if v, err := readNonNegativeIntWithDefault(key, 15); err != nil || v != 30 {
		t.Fatalf("30 got %d %v", v, err)
	}
	t.Setenv(key, "-1")
	if _, err := readNonNegativeIntWithDefault(key, 15); err == nil {
		t.Fatal("negativo debe fallar")
	}
	t.Setenv(key, "abc")
	if _, err := readNonNegativeIntWithDefault(key, 15); err == nil {
		t.Fatal("no numérico debe fallar")
	}
}

func TestCuentaCorrienteEnvDefaults(t *testing.T) {
	for key, want := range map[string]int{
		"CUENTA_CORRIENTE_SYNC_SECONDS":          60,
		"CUENTA_CORRIENTE_RECONCILE_MINUTES":     30,
		"CUENTA_CORRIENTE_RECONCILE_MAX_CLIENTS": 150,
		"CUENTA_CORRIENTE_RECONCILE_MAX_DELETES": 2000,
	} {
		t.Setenv(key, "")
		if v, err := readNonNegativeIntWithDefault(key, want); err != nil || v != want {
			t.Fatalf("%s default %d, got %d %v", key, want, v, err)
		}
	}
	t.Setenv("CUENTA_CORRIENTE_DRY_RUN", "1")
	if !readBoolWithDefault("CUENTA_CORRIENTE_DRY_RUN", false) {
		t.Fatal("dry run 1 debe activar")
	}
}
