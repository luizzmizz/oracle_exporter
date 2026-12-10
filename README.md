# oracle_exporter

Prometheus exporter for Oracle Database. One binary, one config file, multiple targets.

Built with [godror](https://github.com/godror/godror) (ODPI-C) and the [Prometheus Go client](https://github.com/prometheus/client_golang).

---

## Features

- **Multi-target** — single process serves any number of Oracle instances via `/metrics?target=<name>`
- **Auto-detection** — connects at startup and identifies each target as CDB, non-CDB, or ASM; adjusts queries and labels automatically
- **RAC-aware** — uses `gv$` views; every instance appears as a separate `inst_id` label, no extra config needed
- **CDB/PDB-aware** — uses `CDB_*` and `gv$con_*` views for multitenant; every PDB appears as a `pdb` label on all collectors
- **ASM mirror-aware** — capacity metrics account for redundancy factor (EXTERN/NORMAL/HIGH) and `required_mirror_free_mb`
- **Per-target overrides** — any collector can be enabled/disabled or filtered per target
- **Include/exclude filters** — regex-based allowlist and denylist on high-cardinality collectors (sysstat, syswaitclass, systimemodel, event)
- **Wallet auth** — omit username and password; Oracle Net uses the wallet configured via `TNS_ADMIN`
- **Privilege support** — `sysdba`, `sysoper`, `sysasm` for ASM and admin connections

---

## Quick start

```bash
cp config.yaml.example config.yaml
# edit config.yaml with your targets

make                          # builds bin/oracle_exporter (override: make BINARY=/path/x)
scp bin/oracle_exporter oracle-server:/opt/oracle_exporter/

# on the target server:
export ORACLE_HOME=/opt/instantclient
export LD_LIBRARY_PATH=/opt/instantclient
./oracle_exporter_oel9 --config config.yaml
```

---

## Build

The binary is dynamically linked against glibc. Always build via Docker to target OEL/RHEL 9 (glibc 2.34):

```bash
make
```

Output: `bin/oracle_exporter` in the repo (gitignored); override with `make BINARY=/path/to/oracle_exporter`

Prerequisites: Docker (the container handles Go, gcc, and ODPI-C).

```bash
make clean    # remove the Docker build image
```

### Runtime requirements

Oracle Instant Client must be present on the server where the exporter runs:

```bash
export ORACLE_HOME=/opt/instantclient
export LD_LIBRARY_PATH=/opt/instantclient
./oracle_exporter_oel9 --config config.yaml --web.listen-address :9161
```

---

## Configuration

```bash
cp config.yaml.example config.yaml
```

See `config.yaml.example` for a fully annotated reference. Key structure:

```yaml
scrape_timeout: 30s

collectors:          # global defaults
  tablespace:
    enabled: true
  sysstat:
    enabled: true
    include: [...]   # regex allowlist
    exclude: [...]   # regex denylist (applied after include)
  dataguard:
    enabled: false   # off globally, enable per-target

targets:
  prod-cdb:
    connect_string: "scan-vip:1521/PRODCDB"
    username: C##DBSNMP
    password: secret

  prod-asm:
    connect_string: "node1:1521/+ASM1"
    username: ASMSNMP
    password: secret
    privilege: sysdba       # asmsnmp requires sysdba, not sysasm

  legacy-db:
    host: 10.0.0.5
    service: LEGACYDB     # no username/password = wallet auth (TNS_ADMIN must be set)

  prod-cdb-dg:
    connect_string: "scan-vip:1521/PRODCDB"
    username: C##DBSNMP
    password: secret
    collectors:             # per-target override
      dataguard:
        enabled: true
      event:
        exclude: ["^SQL\\*Net"]
```

### Connection fields

| Field | Required | Description |
|---|---|---|
| `connect_string` | yes* | Full Oracle EZConnect string (`host:port/service`) |
| `host` + `service` | yes* | Alternative to `connect_string`; `port` defaults to 1521 |
| `username` | no | Oracle account; omit to use wallet auth |
| `password` | no** | Cleartext password |
| `privilege` | no | `sysdba`, `sysoper`, or `sysasm` |

\* Either `connect_string` or `host`+`service` is required.  
\*\* Required when `username` is set. Omit both to use wallet auth.

#### Wallet authentication

When neither `username` nor `password` is specified, the exporter uses Oracle Net wallet authentication. Oracle Net resolves credentials from the wallet configured in `sqlnet.ora`, which is located via the `TNS_ADMIN` environment variable.

Minimal setup:
- `TNS_ADMIN` set in the service environment (e.g. systemd `Environment=TNS_ADMIN=/etc/oracle_exporter/wallet`)
- `$TNS_ADMIN/sqlnet.ora` containing `SQLNET.WALLET_OVERRIDE = TRUE` and `WALLET_LOCATION`
- `$TNS_ADMIN/cwallet.sso` with a credential entry for each wallet-auth target

One wallet covers all wallet-auth targets in the same exporter instance.

---

## Auto-detection

On startup the exporter connects to each target and queries:

| Condition | Target type | Behaviour |
|---|---|---|
| Instance name starts with `+ASM` | ASM | Only `asm_diskgroup` collector runs |
| `v$database.cdb = YES` | CDB | Uses `CDB_*` views; `pdb` + `inst_id` labels |
| Otherwise | non-CDB | Uses `DBA_*` views; `inst_id` label, `pdb` is empty |

---

## Collectors

### `tablespace`

Space usage per tablespace. One bulk query covers all tablespaces.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_tablespace_used_bytes` | Gauge | `pdb`, `tablespace`, `contents`, `status` | Used bytes |
| `oracle_tablespace_total_bytes` | Gauge | `pdb`, `tablespace`, `contents`, `status` | Total (incl. autoextend) |
| `oracle_tablespace_free_bytes` | Gauge | `pdb`, `tablespace`, `contents`, `status` | Free bytes |

CDB: queries `CDB_TABLESPACE_USAGE_METRICS` + `CDB_TABLESPACES` + `v$containers` (skips MOUNTED PDBs).  
non-CDB: queries `dba_tablespace_usage_metrics` + `dba_tablespaces`.

---

### `tablespace_io`

Physical I/O per tablespace, from `gv$filestat` (permanent datafiles) unioned with `gv$tempstat` (tempfiles — `v$filestat` alone never covers TEMP tablespaces) grouped by tablespace (bounded cardinality, unlike per-datafile stats). All values are cumulative since instance startup — use `rate()`/`increase()`.

`v$filestat` is instance-scoped: each RAC instance only tracks I/O it personally issued. This collector uses `gv$filestat`/`gv$datafile` with an `inst_id` label (same convention as `sysstat`/`syswaitclass`/`systimemodel`/`event`) — on single-instance targets `inst_id` is just always `1`. Aggregate across instances in PromQL with `sum by (pdb, tablespace) (...)`.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_tablespace_io_reads_total` | Counter | `inst_id`, `pdb`, `tablespace` | Physical reads |
| `oracle_tablespace_io_writes_total` | Counter | `inst_id`, `pdb`, `tablespace` | Physical writes |
| `oracle_tablespace_io_read_bytes_total` | Counter | `inst_id`, `pdb`, `tablespace` | Physical bytes read |
| `oracle_tablespace_io_write_bytes_total` | Counter | `inst_id`, `pdb`, `tablespace` | Physical bytes written |
| `oracle_tablespace_io_read_time_centiseconds_total` | Counter | `inst_id`, `pdb`, `tablespace` | Cumulative read time |
| `oracle_tablespace_io_write_time_centiseconds_total` | Counter | `inst_id`, `pdb`, `tablespace` | Cumulative write time |

CDB: unions `gv$filestat`/`CDB_DATA_FILES` with `gv$tempstat`/`CDB_TEMP_FILES` (joined on `file_id = file#` and `con_id`), then `v$containers` for the PDB name.  
non-CDB: unions `gv$filestat`/`dba_data_files` with `gv$tempstat`/`dba_temp_files` (joined on `file_id = file#`).  
Block size for byte conversion is derived per-file from `gv$datafile`/`gv$tempfile` (bigfile tablespaces can differ).

---

### `asm_diskgroup`

Mirror-aware capacity metrics from `V$ASM_DISKGROUP`.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_asm_diskgroup_used_bytes` | Gauge | `diskgroup`, `type`, `state` | Used bytes (effective capacity) |
| `oracle_asm_diskgroup_total_bytes` | Gauge | `diskgroup`, `type`, `state` | Effective total (raw minus mirror overhead) |
| `oracle_asm_diskgroup_free_bytes` | Gauge | `diskgroup`, `type`, `state` | Usable free bytes (`usable_file_mb`) |
| `oracle_asm_diskgroup_offline_disks` | Gauge | `diskgroup`, `type`, `state` | Offline disk count |

Redundancy factors applied to `(total_mb - required_mirror_free_mb)`: EXTERN÷1, NORMAL÷2, HIGH÷3.

---

### `session`

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_session_count` | Gauge | `inst_id`, `pdb`, `status`, `type` | Sessions grouped by instance, PDB, status and type |

CDB: `gv$session` joined with `v$containers` for PDB name.  
non-CDB: `gv$session`, `pdb` is empty.

---

### `sysstat`

Cumulative statistics from `gv$sysstat`. Supports `include`/`exclude` filters.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_sysstat_value_total` | Counter | `inst_id`, `pdb`, `name` | Cumulative statistic value |

CDB: `gv$con_sysstat` joined with `v$containers`.  
non-CDB: `gv$sysstat`, `pdb` is empty.

Use `rate(oracle_sysstat_value_total[10m])` in Prometheus. Counter resets on instance restart are handled automatically.

---

### `syswaitclass`

Wait class aggregates from `gv$system_wait_class`. Supports `include`/`exclude` filters.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_wait_class_waits_total` | Counter | `inst_id`, `pdb`, `wait_class` | Total wait count |
| `oracle_wait_class_time_waited_centiseconds_total` | Counter | `inst_id`, `pdb`, `wait_class` | Total wait time in centiseconds |

CDB: `gv$con_system_wait_class` joined with `v$containers`.  
non-CDB: `gv$system_wait_class`, `pdb` is empty.

---

### `systimemodel`

Time model statistics from `gv$sys_time_model`. Supports `include`/`exclude` filters.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_time_model_microseconds_total` | Counter | `inst_id`, `pdb`, `name` | Cumulative time in microseconds |

CDB: `gv$con_sys_time_model` joined with `v$containers`.  
non-CDB: `gv$sys_time_model`, `pdb` is empty.

Key entries: `DB time`, `DB CPU`, `sql execute elapsed time`, `parse time elapsed`.

---

### `event`

Wait event statistics from `gv$system_event`. Supports `include`/`exclude` filters.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_event_waits_total` | Counter | `inst_id`, `pdb`, `event`, `wait_class` | Total wait count |
| `oracle_event_time_waited_centiseconds_total` | Counter | `inst_id`, `pdb`, `event`, `wait_class` | Total wait time in centiseconds |
| `oracle_event_timeouts_total` | Counter | `inst_id`, `pdb`, `event`, `wait_class` | Total timeout count |

CDB: `gv$con_system_event` joined with `v$containers`.  
non-CDB: `gv$system_event`, `pdb` is empty.

---

### `flash_recovery_area`

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_fra_limit_bytes` | Gauge | — | Configured FRA size limit |
| `oracle_fra_used_bytes` | Gauge | — | Space used |
| `oracle_fra_reclaimable_bytes` | Gauge | — | Space reclaimable |

Source: `v$recovery_file_dest`.

---

### `uptime`

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_instance_uptime_seconds` | Gauge | `inst_id`, `instance_name`, `version`, `status` | Seconds since last startup |

Source: `gv$instance`. On RAC, one row per node.

---

### `dataguard`

Disabled by default. Enable on primary/standby targets.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_dataguard_lag_seconds` | Gauge | `name` | Transport lag and apply lag in seconds |

Source: `v$dataguard_stats`. Parses `+HH:MM:SS` and `+DD HH:MM:SS` formats.

---

### `sanity`

Detects datafiles whose current size has grown past their autoextend `maxsize`. Fires only when the condition exists — silence is good.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_datafile_over_maxsize` | Gauge | `pdb`, `tablespace`, `file_name` | 1 when datafile bytes > maxbytes (and autoextensible) |

CDB: `CDB_DATA_FILES`. non-CDB: `dba_data_files`.

---

### `rman`

RMAN backup age and duration per job type, derived from `v$backup_set_details` + `v$backup_datafile`. One row per `(device_type, backup_type, incremental_level)` combination, reflecting the most recent completed job of each type. Controlfile-only autobackups (backup type `D` with no datafile entries) are excluded.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_rman_backup_age_seconds` | Gauge | `device_type`, `backup_type`, `incremental_level` | Seconds since the last completed backup of this type |
| `oracle_rman_backup_duration_seconds` | Gauge | `device_type`, `backup_type`, `incremental_level` | Elapsed seconds of the most recent backup job |

`backup_type` values: `full`, `incremental`, `archivelog`.  
`incremental_level`: `0` or `1` for incremental backups; empty string for full and archivelog.

---

### `memory`

SGA and PGA sizing, from `v$` views only (no AWR, no Diagnostics Pack; works on SE2). In a CDB everything is read from the root and covers the whole instance.

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_sga_component_bytes` | Gauge | `inst_id`, `component` | Current size per SGA component (`gv$sga_dynamic_components`) |
| `oracle_sga_component_resize_ops_total` | Counter | `inst_id`, `component` | Resize operations since startup |
| `oracle_memory_parameter_bytes` | Gauge | `inst_id`, `parameter` | `sga_target`, `sga_max_size`, `pga_aggregate_target`, `pga_aggregate_limit`, `memory_target`, `memory_max_target` (0 = not set) |
| `oracle_pga_bytes` | Gauge | `inst_id`, `stat` | `allocated`, `inuse`, `freeable`, `max_allocated` (high-water mark since startup), from `gv$pgastat` |
| `oracle_pga_over_allocation_total` | Counter | `inst_id` | Times PGA exceeded `pga_aggregate_target` since startup; any increase means the target is too small |
| `oracle_sga_target_advice_size_bytes` | Gauge | `inst_id`, `size_factor` | SGA size the advisor evaluated |
| `oracle_sga_target_advice_db_time_factor` | Gauge | `inst_id`, `size_factor` | Estimated DB time relative to today (1 = no change) |
| `oracle_sga_target_advice_physical_reads` | Gauge | `inst_id`, `size_factor` | Estimated physical reads |
| `oracle_pga_target_advice_size_bytes` | Gauge | `inst_id`, `size_factor` | PGA target the advisor evaluated |
| `oracle_pga_target_advice_cache_hit_percent` | Gauge | `inst_id`, `size_factor` | Estimated PGA cache hit % |
| `oracle_pga_target_advice_overalloc_count` | Gauge | `inst_id`, `size_factor` | Estimated over-allocations (> 0 = too small) |

CDB targets also get a per-container view. Memory belongs to the instance, so the metrics above are the whole CDB (right for sizing); these show who uses it:

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_pdb_memory_bytes` | Gauge | `inst_id`, `pdb`, `area` | SGA use per container, last minute, `area` = `sga`, `buffer_cache`, `shared_pool` (`gv$rsrcpdbmetric`; empty without an active CDB resource plan, `DEFAULT_CDB_PLAN` counts) |
| `oracle_pdb_session_pga_bytes` | Gauge | `inst_id`, `pdb` | `session pga memory` summed per container; `pdb=""` = background processes and sessions not in a PDB. The sum over all `pdb` tracks `oracle_pga_bytes{stat="inuse"}` |
| `oracle_pdb_memory_parameter_bytes` | Gauge | `inst_id`, `pdb`, `parameter` | Memory parameters set at PDB level (12.2+: `sga_target`, `sga_min_size`, `db_cache_size`, `shared_pool_size`, `pga_aggregate_target`, `pga_aggregate_limit`); only non-zero values, so no series when no PDB has a cap |

`gv$rsrcpdbmetric` also has a `pga_bytes` column; it is not used because it reported a few MB per PDB against hundreds allocated (19c, DEVA).

The advisor views (`gv$sga_target_advice`, `gv$pga_target_advice`) change slowly, so they are queried at most every 15 minutes and served from cache in between. `gv$sga_target_advice` is empty when `sga_target = 0` (manual SGA or AMM).

Can the SGA shrink? Read `oracle_sga_target_advice_db_time_factor` across `size_factor`: if it stays at ~1 down to `0.5`, half the SGA costs no DB time.

---

### `resource_limit`

| Metric | Type | Labels | Description |
|---|---|---|---|
| `oracle_resource_current_utilization` | Gauge | `inst_id`, `resource` | Current utilisation |
| `oracle_resource_max_utilization` | Gauge | `inst_id`, `resource` | Highest utilisation since startup |
| `oracle_resource_limit` | Gauge | `inst_id`, `resource` | Limit; no series when `UNLIMITED` |

Source: `gv$resource_limit` (~20 resources per instance; trim with `include`/`exclude` on the resource name). `sessions` and `processes` count every session/process, background included, which is what the limit applies to. Usage %:

```promql
oracle_resource_current_utilization{resource=~"sessions|processes"}
  / oracle_resource_limit * 100
```

---

### Scrape self-metrics

Emitted automatically for every collector, every scrape:

| Metric | Labels | Description |
|---|---|---|
| `oracle_scrape_collector_success` | `collector` | 1 = ok, 0 = error |
| `oracle_scrape_collector_duration_seconds` | `collector` | Query duration |

---

## HTTP endpoints

| Endpoint | Description |
|---|---|
| `/metrics?target=<name>` | Prometheus metrics for a named target |
| `/targets` | Tab-separated list of configured targets with db name, CDB flag, ASM flag |
| `/` | Landing page with links |

---

## Prometheus scrape config

```yaml
scrape_configs:
  - job_name: oracle
    static_configs:
      - targets: [prod-cdb, prod-asm, legacy-db]
    relabel_configs:
      - source_labels: [__address__]
        target_label: __param_target
      - source_labels: [__param_target]
        target_label: instance
      - target_label: __address__
        replacement: localhost:9161
```

---

## RAC and CDB topology

A 2-node RAC CDB with 3 PDBs needs **one target entry**:

- `gv$` views expose per-instance rows → `inst_id` label distinguishes nodes
- `CDB_*` views expose per-PDB rows → `pdb` label distinguishes PDBs
- No extra config, no per-node connections

For an ASM cluster, add one target per ASM instance (or use the SCAN if ASM is accessible through it). ASM targets are auto-detected and run only the `asm_diskgroup` collector — add `privilege: sysdba` since `asmsnmp` holds SYSDBA, not SYSASM.
