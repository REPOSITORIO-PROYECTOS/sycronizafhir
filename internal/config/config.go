package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	LocalPostgresURL    string
	DBSourceMode        string
	DBSourcePriority    []string
	SQLitePath          string
	SupabaseURL         string
	SupabaseServiceRole string
	SupabaseRealtimeURL string
	SupabaseDBHost      string
	SupabaseDBPort      int
	SupabaseDBUser      string
	SupabaseDBPassword  string
	SupabaseDBName      string
	SupabaseDBSSLMode   string
	SupabaseDBURL       string
	OutboundInterval    time.Duration
	DeviceID            string
	DevicePresenceEvery time.Duration
	RealtimeChannel     string
	RealtimeSchema      string
	RealtimeTable       string
	SourceSchema        string
	ExcludeTables       []string
	BootstrapChunkSize  int
	AuditInterval       time.Duration
	InboundClientesInterval     time.Duration
	InboundPedidosInterval      time.Duration
	InboundPedidoPaginaInterval time.Duration
	InboundPendientesInterval   time.Duration
	// PendientesReconcileInterval: cada cuánto se compara `pendientes` completa
	// ERP vs Supabase. 0 = deshabilitado.
	PendientesReconcileInterval time.Duration
	// Cuenta corriente ERP → Supabase (saldos de la tienda y Picking).
	// CuentaCorrienteSyncInterval: incremental por fecha/hora de modificación. 0 = apagado.
	CuentaCorrienteSyncInterval time.Duration
	// CuentaCorrienteReconcileInterval: compara por cliente (movimientos, último
	// saldo, sumas) y vuelve a copiar los que difieren. 0 = apagado.
	CuentaCorrienteReconcileInterval   time.Duration
	CuentaCorrienteReconcileMaxClients int
	CuentaCorrienteReconcileMaxDeletes int
	// CuentaCorrienteDryRun: solo registra en el log lo que haría, sin escribir.
	CuentaCorrienteDryRun bool
	ImageSyncEnabled            bool
	ImageSyncInterval      time.Duration
	ImageSyncAutoBatch     int
	ImageLocalBasePath     string
	StorageBucketProductos string
}

func Load() (Config, error) {
	loadDotEnvFiles()
	// Desde 1.6.27 no hay credenciales embebidas en el binario: todo sale del .env
	// (junto al ejecutable) o del entorno. Si falta algo, Load() falla con la lista.

	intervalSeconds, err := readIntWithDefault("OUTBOUND_INTERVAL_SECONDS", 60)
	if err != nil {
		return Config{}, err
	}

	presenceSeconds, err := readIntWithDefault("DEVICE_PRESENCE_INTERVAL_SECONDS", 60)
	if err != nil {
		return Config{}, err
	}

	bootstrapChunkSize, err := readIntWithDefault("BOOTSTRAP_CHUNK_SIZE", 500)
	if err != nil {
		return Config{}, err
	}

	auditHours, err := readIntWithDefault("SYNC_AUDIT_INTERVAL_HOURS", 6)
	if err != nil {
		return Config{}, err
	}

	imageSyncSeconds, err := readIntWithDefault("IMAGE_SYNC_INTERVAL_SECONDS", 300)
	if err != nil {
		return Config{}, err
	}

	imageSyncAutoBatch, err := readIntWithDefault("IMAGE_SYNC_AUTO_BATCH", 150)
	if err != nil {
		return Config{}, err
	}

	inboundClientesSeconds, err := readIntWithDefault("INBOUND_CLIENTES_INTERVAL_SECONDS", 120)
	if err != nil {
		return Config{}, err
	}

	inboundPedidoPaginaSeconds, err := readIntWithDefault("INBOUND_PEDIDO_PAGINA_INTERVAL_SECONDS", 120)
	if err != nil {
		return Config{}, err
	}

	inboundPendientesSeconds, err := readIntWithDefault("INBOUND_PENDIENTES_INTERVAL_SECONDS", 120)
	if err != nil {
		return Config{}, err
	}

	// Reconcile completo de pendientes (tabla chica): default 15 min, 0 lo apaga.
	pendientesReconcileMinutes, err := readNonNegativeIntWithDefault("PENDIENTES_RECONCILE_MINUTES", 15)
	if err != nil {
		return Config{}, err
	}

	ccSyncSeconds, err := readNonNegativeIntWithDefault("CUENTA_CORRIENTE_SYNC_SECONDS", 60)
	if err != nil {
		return Config{}, err
	}
	ccReconcileMinutes, err := readNonNegativeIntWithDefault("CUENTA_CORRIENTE_RECONCILE_MINUTES", 30)
	if err != nil {
		return Config{}, err
	}
	ccReconcileMaxClients, err := readNonNegativeIntWithDefault("CUENTA_CORRIENTE_RECONCILE_MAX_CLIENTS", 150)
	if err != nil {
		return Config{}, err
	}
	ccReconcileMaxDeletes, err := readNonNegativeIntWithDefault("CUENTA_CORRIENTE_RECONCILE_MAX_DELETES", 2000)
	if err != nil {
		return Config{}, err
	}

	// Picking PATCH K/V/E en Supabase es inmediato; este poll baja la letra al ERP.
	// 15s: respuesta rápida en Gestiona sin websocket UPDATE (ruido + fallback igual).
	inboundPedidosSeconds, err := readIntWithDefault("INBOUND_PEDIDOS_INTERVAL_SECONDS", 15)
	if err != nil {
		return Config{}, err
	}

	sqlitePath, err := ResolveSQLiteQueuePath(readStringWithDefault("SQLITE_QUEUE_PATH", "./sync_queue.db"))
	if err != nil {
		return Config{}, fmt.Errorf("resolve SQLITE_QUEUE_PATH: %w", err)
	}

	cfg := Config{
		LocalPostgresURL:    os.Getenv("LOCAL_POSTGRES_URL"),
		DBSourceMode:        readStringWithDefault("DB_SOURCE_MODE", "manual"),
		DBSourcePriority:    readCSVWithDefault("DB_SOURCE_PRIORITY", []string{"docker", "local"}),
		SQLitePath:          sqlitePath,
		SupabaseURL:         os.Getenv("SUPABASE_URL"),
		SupabaseServiceRole: resolveSupabaseServiceRoleKey(),
		SupabaseRealtimeURL: os.Getenv("SUPABASE_REALTIME_URL"),
		SupabaseDBHost:      os.Getenv("HOST_SUPABASE"),
		SupabaseDBPort:      readIntOrDefaultNoError("PUERTO_SUPABASE", 5432),
		SupabaseDBUser:      os.Getenv("USUARIO_SUPABASE"),
		SupabaseDBPassword:  os.Getenv("CONTRASENA_SUPABASE"),
		SupabaseDBName:      readStringWithDefault("SUPABASE_DB_NAME", "postgres"),
		SupabaseDBSSLMode:   readStringWithDefault("SUPABASE_DB_SSLMODE", "require"),
		SupabaseDBURL:       os.Getenv("SUPABASE_DB_URL"),
		OutboundInterval:    time.Duration(intervalSeconds) * time.Second,
		DeviceID:            strings.TrimSpace(os.Getenv("DEVICE_ID")),
		DevicePresenceEvery: time.Duration(presenceSeconds) * time.Second,
		RealtimeChannel:     readStringWithDefault("SUPABASE_REALTIME_CHANNEL", "realtime:public:pedidos"),
		RealtimeSchema:      readStringWithDefault("SUPABASE_REALTIME_SCHEMA", "public"),
		RealtimeTable:       readStringWithDefault("SUPABASE_REALTIME_TABLE", "pedidos"),
		SourceSchema:        readStringWithDefault("SYNC_SOURCE_SCHEMA", "public"),
		ExcludeTables:       readCSV("SYNC_EXCLUDE_TABLES"),
		BootstrapChunkSize:       bootstrapChunkSize,
		AuditInterval:            time.Duration(auditHours) * time.Hour,
		InboundClientesInterval:     time.Duration(inboundClientesSeconds) * time.Second,
		InboundPedidosInterval:      time.Duration(inboundPedidosSeconds) * time.Second,
		InboundPedidoPaginaInterval: time.Duration(inboundPedidoPaginaSeconds) * time.Second,
		InboundPendientesInterval:   time.Duration(inboundPendientesSeconds) * time.Second,
		PendientesReconcileInterval: time.Duration(pendientesReconcileMinutes) * time.Minute,
		CuentaCorrienteSyncInterval:        time.Duration(ccSyncSeconds) * time.Second,
		CuentaCorrienteReconcileInterval:   time.Duration(ccReconcileMinutes) * time.Minute,
		CuentaCorrienteReconcileMaxClients: ccReconcileMaxClients,
		CuentaCorrienteReconcileMaxDeletes: ccReconcileMaxDeletes,
		CuentaCorrienteDryRun:              readBoolWithDefault("CUENTA_CORRIENTE_DRY_RUN", false),
		ImageSyncEnabled:            readBoolWithDefault("IMAGE_SYNC_ENABLED", true),
		ImageSyncInterval:        time.Duration(imageSyncSeconds) * time.Second,
		ImageSyncAutoBatch:       imageSyncAutoBatch,
		ImageLocalBasePath:       readStringWithDefault("IMAGE_LOCAL_BASE_PATH", `C:\Sys_Image`),
		StorageBucketProductos:   readStringWithDefault("SUPABASE_STORAGE_BUCKET_PRODUCTOS", "productos"),
	}

	if override, ok, overrideErr := LoadLocalDBOverride(); overrideErr == nil && ok {
		cfg.LocalPostgresURL = override.LocalPostgresURL
	}

	cfg.DBSourceMode = normalizeSourceMode(cfg.DBSourceMode)
	cfg.DBSourcePriority = normalizeSourcePriority(cfg.DBSourcePriority)

	if err := validateRequired(cfg); err != nil {
		return Config{}, err
	}

	if isPlaceholderSecret(cfg.SupabaseServiceRole) {
		return Config{}, errors.New("SUPABASE_SERVICE_ROLE_KEY is using a placeholder value")
	}

	if err := validateSupabaseServiceRoleKey(cfg.SupabaseServiceRole); err != nil {
		return Config{}, err
	}

	if err := validateSameSupabaseProject(cfg); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func normalizeSourceMode(value string) string {
	mode := strings.TrimSpace(strings.ToLower(value))
	switch mode {
	case "auto-fallback":
		return "auto-fallback"
	default:
		return "manual"
	}
}

func normalizeSourcePriority(values []string) []string {
	if len(values) == 0 {
		return []string{"docker", "local"}
	}

	seen := map[string]bool{}
	normalized := make([]string, 0, len(values))
	for _, item := range values {
		candidate := strings.TrimSpace(strings.ToLower(item))
		if candidate != "docker" && candidate != "local" {
			continue
		}
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		normalized = append(normalized, candidate)
	}

	if len(normalized) == 0 {
		return []string{"docker", "local"}
	}
	if len(normalized) == 1 {
		if normalized[0] == "docker" {
			return []string{"docker", "local"}
		}
		return []string{"local", "docker"}
	}
	return normalized
}

func (c Config) SupabaseDBDSN() string {
	if strings.TrimSpace(c.SupabaseDBURL) != "" {
		return c.SupabaseDBURL
	}

	return fmt.Sprintf(
		"postgres://%s:%s@%s:%d/%s?sslmode=%s",
		c.SupabaseDBUser,
		c.SupabaseDBPassword,
		c.SupabaseDBHost,
		c.SupabaseDBPort,
		c.SupabaseDBName,
		c.SupabaseDBSSLMode,
	)
}

func readCSV(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return []string{}
	}

	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		values = append(values, item)
	}

	return values
}

func readCSVWithDefault(key string, fallback []string) []string {
	values := readCSV(key)
	if len(values) == 0 {
		return append([]string{}, fallback...)
	}
	return values
}

func readStringWithDefault(key, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}

	return value
}

func readIntWithDefault(key string, fallback int) (int, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}

	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer: %w", key, err)
	}

	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}

	return parsed, nil
}

// readNonNegativeIntWithDefault acepta 0 (p. ej. para deshabilitar un worker).
func readNonNegativeIntWithDefault(key string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer: %w", key, err)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("%s must be zero or greater", key)
	}
	return parsed, nil
}

func readBoolWithDefault(key string, fallback bool) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if value == "" {
		return fallback
	}
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func readIntOrDefaultNoError(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func isPlaceholderSecret(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return true
	}

	placeholderFragments := []string{
		"your-service-role-key",
		"your-project",
		"changeme",
		"replace-me",
		"placeholder",
	}

	for _, fragment := range placeholderFragments {
		if strings.Contains(normalized, fragment) {
			return true
		}
	}

	return false
}

// loadDotEnvFiles loads .env from the executable directory first (installed app in
// Program Files) and then from the process working directory (dev: repo root).
// godotenv does not override variables already set in the environment.
func loadDotEnvFiles() {
	if exePath, err := os.Executable(); err == nil {
		_ = godotenv.Load(filepath.Join(filepath.Dir(exePath), ".env"))
	}
	_ = godotenv.Load()
}
