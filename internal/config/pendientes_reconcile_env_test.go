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
