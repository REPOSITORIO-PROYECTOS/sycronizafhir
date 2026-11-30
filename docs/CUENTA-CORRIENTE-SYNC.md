# Sync de cuenta corriente (1.6.30)

## Qué hace
- `cuenta_corriente` del ERP (base local `mascotas`) se replica en Supabase con un worker propio (`internal/sync/cuenta_corriente.go`), por fuera de `enabled_tables`.
- **Incremental** (`CUENTA_CORRIENTE_SYNC_SECONDS`, default 60): filas con `fecha_modificacion + hora_modificacion` posterior al checkpoint `cuenta_corriente_outbound_since` (cola SQLite). Primer arranque: 24 h atrás.
- **Reconcile por cliente** (`CUENTA_CORRIENTE_RECONCILE_MINUTES`, default 30; primer ciclo a los 3 min): una consulta de resumen por cliente en cada lado (cantidad, último `dia_movi`, último `cc_saldo`, suma debe, suma haber). Para cada cliente distinto (máx. `CUENTA_CORRIENTE_RECONCILE_MAX_CLIENTS`, default 150, primero los de mayor diferencia de saldo) carga sus filas de los dos lados, sube altas y cambios (sin comparar el sello) y borra de Supabase los movimientos que no existen en el ERP.
- El poller cc-sync de Mi perfil sigue funcionando igual; los dos escriben lo mismo (upsert idempotente).

## Guardas
- Aborta el ciclo si el ERP devuelve 0 clientes o menos del 50 % de filas que Supabase.
- Por cliente: no borra si el ERP no tiene filas para ese cliente, ni más de la mitad de su réplica (si son más de 20 filas).
- Tope de `CUENTA_CORRIENTE_RECONCILE_MAX_DELETES` (default 2000) bajas por ciclo; lo bloqueado queda en el log.
- `CUENTA_CORRIENTE_DRY_RUN=1`: simulación, registra todo en el log sin escribir (ni checkpoint).

## Sello (fecha/hora_modificacion)
Supabase tiene `tr_cuenta_corriente_modificacion` (BEFORE INSERT OR UPDATE) que pone `CURRENT_DATE` y la hora del servidor (UTC). Los upserts de esta tabla corren con `SET LOCAL session_replication_role = replica` dentro de una transacción para conservar el sello del ERP. Si el usuario de la base no tiene permiso, se registra "sin modo réplica" y se sigue con el trigger (el saldo se copia igual). Probado contra Postgres 17 con superusuario (conserva sello) y con rol sin permiso (cae al trigger).

## Volumen de la primera carga (medido el 30/11/2026)
- ERP: 411.991 movimientos, 1.403 clientes. Supabase: 330.056 movimientos, 1.388 clientes.
- 532 clientes con saldo distinto, ~82 mil movimientos faltantes, 3 clientes con movimientos de más.
- Con 150 clientes por ciclo y ciclos cada 30 min, se pone al día en ~4 ciclos (~2 h). Para hacerlo en una sola pasada: `CUENTA_CORRIENTE_RECONCILE_MAX_CLIENTS=0` (sin tope).

## Instalación sugerida
1. Backup de `cuenta_corriente` en Supabase (dump o export) y del `.env`.
2. Primer arranque con `CUENTA_CORRIENTE_DRY_RUN=1`: revisar en el log "[simulación] reconcile cuenta corriente: ..." (clientes, altas, bajas, bloqueos).
3. Si cierra, `CUENTA_CORRIENTE_DRY_RUN=0` y reiniciar.

## Volver atrás
- Apagar sin reinstalar: `CUENTA_CORRIENTE_SYNC_SECONDS=0` y `CUENTA_CORRIENTE_RECONCILE_MINUTES=0` en el `.env` y reiniciar.
- Reinstalar 1.6.29 (o 1.6.26) desde el backup.
- Los datos copiados son los del ERP; si hiciera falta, restaurar `cuenta_corriente` desde el backup del paso 1.
