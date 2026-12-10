package collector

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// MemoryCollector exposes SGA/PGA sizing from v$ views only (no AWR, no
// Diagnostics Pack, works on SE2):
//
//   - gv$sga_dynamic_components   current size + resize operations per SGA component
//   - gv$parameter                sga_target, sga_max_size, pga_aggregate_*, memory_*
//   - gv$pgastat                  PGA allocated / in use / max allocated, over-allocation count
//   - gv$sga_target_advice        estimated DB time and physical reads per SGA size factor
//   - gv$pga_target_advice        estimated cache hit % and over-allocations per PGA size factor
//
// The two advice views change slowly and return ~20 rows each per instance, so
// they are queried at most once every adviceInterval and re-emitted from cache
// in between.
//
// In a CDB all views are read from the root, which reports the whole instance.
// Rows are de-duplicated per (metric, labels) so a view that returns one row per
// container can never break the scrape with a duplicate-series error.

const adviceInterval = 15 * time.Minute

var (
	sgaComponentBytesDesc = prometheus.NewDesc(
		"oracle_sga_component_bytes",
		"Current size of an SGA component (gv$sga_dynamic_components.current_size)",
		[]string{"inst_id", "component"}, nil,
	)
	sgaComponentResizeOpsDesc = prometheus.NewDesc(
		"oracle_sga_component_resize_ops_total",
		"Resize operations on an SGA component since instance startup (gv$sga_dynamic_components.oper_count)",
		[]string{"inst_id", "component"}, nil,
	)
	memoryParameterBytesDesc = prometheus.NewDesc(
		"oracle_memory_parameter_bytes",
		"Memory sizing init parameter value in bytes (0 = not set)",
		[]string{"inst_id", "parameter"}, nil,
	)
	pgaBytesDesc = prometheus.NewDesc(
		"oracle_pga_bytes",
		"PGA memory from gv$pgastat: allocated, inuse, freeable, max_allocated (high-water mark since startup)",
		[]string{"inst_id", "stat"}, nil,
	)
	pgaOverAllocationDesc = prometheus.NewDesc(
		"oracle_pga_over_allocation_total",
		"Times PGA had to exceed pga_aggregate_target since instance startup (gv$pgastat 'over allocation count')",
		[]string{"inst_id"}, nil,
	)

	pdbMemoryBytesDesc = prometheus.NewDesc(
		"oracle_pdb_memory_bytes",
		"SGA use per container, last minute (gv$rsrcpdbmetric); area = sga, buffer_cache, shared_pool. CDB only, needs an active CDB resource plan",
		[]string{"inst_id", "pdb", "area"}, nil,
	)
	pdbSessionPGABytesDesc = prometheus.NewDesc(
		"oracle_pdb_session_pga_bytes",
		"Session PGA per container ('session pga memory'); pdb=\"\" = background/unattached. CDB only",
		[]string{"inst_id", "pdb"}, nil,
	)
	pdbMemoryParameterBytesDesc = prometheus.NewDesc(
		"oracle_pdb_memory_parameter_bytes",
		"Memory parameter set at PDB level (a cap/guarantee for that PDB); only non-zero values. CDB only",
		[]string{"inst_id", "pdb", "parameter"}, nil,
	)

	sgaAdviceSizeDesc = prometheus.NewDesc(
		"oracle_sga_target_advice_size_bytes",
		"SGA size evaluated by the SGA target advisor at this size factor",
		[]string{"inst_id", "size_factor"}, nil,
	)
	sgaAdviceDBTimeFactorDesc = prometheus.NewDesc(
		"oracle_sga_target_advice_db_time_factor",
		"Estimated DB time at this SGA size relative to the current size (1 = no change)",
		[]string{"inst_id", "size_factor"}, nil,
	)
	sgaAdvicePhysicalReadsDesc = prometheus.NewDesc(
		"oracle_sga_target_advice_physical_reads",
		"Estimated physical reads at this SGA size",
		[]string{"inst_id", "size_factor"}, nil,
	)
	pgaAdviceSizeDesc = prometheus.NewDesc(
		"oracle_pga_target_advice_size_bytes",
		"pga_aggregate_target evaluated by the PGA target advisor at this size factor",
		[]string{"inst_id", "size_factor"}, nil,
	)
	pgaAdviceCacheHitDesc = prometheus.NewDesc(
		"oracle_pga_target_advice_cache_hit_percent",
		"Estimated PGA cache hit percentage at this PGA target",
		[]string{"inst_id", "size_factor"}, nil,
	)
	pgaAdviceOverallocDesc = prometheus.NewDesc(
		"oracle_pga_target_advice_overalloc_count",
		"Estimated PGA over-allocations at this PGA target (> 0 means the target is too small)",
		[]string{"inst_id", "size_factor"}, nil,
	)
)

var pgaStats = map[string]string{
	"total PGA allocated":       "allocated",
	"total PGA inuse":           "inuse",
	"total freeable PGA memory": "freeable",
	"maximum PGA allocated":     "max_allocated",
}

type MemoryCollector struct {
	isCDB bool

	mu          sync.Mutex
	adviceAt    time.Time
	adviceCache []prometheus.Metric
}

func (c *MemoryCollector) Name() string { return "memory" }

func (c *MemoryCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	seen := map[string]bool{}
	emit := func(desc *prometheus.Desc, vt prometheus.ValueType, v float64, labels ...string) {
		key := desc.String() + "\x00" + strings.Join(labels, "\x00")
		if seen[key] {
			return
		}
		seen[key] = true
		ch <- prometheus.MustNewConstMetric(desc, vt, v, labels...)
	}

	// Each part runs even if an earlier one failed: a missing grant on one
	// view must not blank the others. Any error marks the collector failed.
	var errs []error
	errs = append(errs, c.sga(ctx, db, emit))
	errs = append(errs, c.parameters(ctx, db, emit))
	errs = append(errs, c.pga(ctx, db, emit))
	if c.isCDB {
		errs = append(errs, c.pdbMemory(ctx, db, emit))
		errs = append(errs, c.pdbSessionPGA(ctx, db, emit))
		errs = append(errs, c.pdbParameters(ctx, db, emit))
	}
	errs = append(errs, c.advice(ctx, db, ch))
	return errors.Join(errs...)
}

// pdbMemory: SGA use per container from the Resource Manager metrics
// (last minute). Empty when no CDB resource plan is active.
func (c *MemoryCollector) pdbMemory(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT m.inst_id, ct.name, m.sga_bytes, m.buffer_cache_bytes, m.shared_pool_bytes
		FROM gv$rsrcpdbmetric m
		JOIN gv$containers ct ON ct.inst_id = m.inst_id AND ct.con_id = m.con_id
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var pdb string
		var sga, bc, sp sql.NullFloat64
		if err := rows.Scan(&instID, &pdb, &sga, &bc, &sp); err != nil {
			return err
		}
		id := strconv.Itoa(instID)
		for _, a := range []struct {
			area string
			v    sql.NullFloat64
		}{{"sga", sga}, {"buffer_cache", bc}, {"shared_pool", sp}} {
			if a.v.Valid {
				emit(pdbMemoryBytesDesc, prometheus.GaugeValue, a.v.Float64, id, pdb, a.area)
			}
		}
	}
	return rows.Err()
}

// pdbSessionPGA: 'session pga memory' summed per container. Background
// processes and sessions not attached to a PDB have con_id 0 and get pdb="",
// so the sum over all pdb values is comparable with oracle_pga_bytes{stat="inuse"}.
func (c *MemoryCollector) pdbSessionPGA(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT s.inst_id, ct.name, SUM(st.value)
		FROM gv$sesstat st
		JOIN v$statname n ON n.statistic# = st.statistic# AND n.name = 'session pga memory'
		JOIN gv$session s ON s.inst_id = st.inst_id AND s.sid = st.sid
		LEFT JOIN gv$containers ct ON ct.inst_id = s.inst_id AND ct.con_id = s.con_id
		GROUP BY s.inst_id, ct.name
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var pdb sql.NullString
		var v float64
		if err := rows.Scan(&instID, &pdb, &v); err != nil {
			return err
		}
		emit(pdbSessionPGABytesDesc, prometheus.GaugeValue, v, strconv.Itoa(instID), pdb.String)
	}
	return rows.Err()
}

// pdbParameters: memory caps set at PDB level (12.2+). Only non-zero values
// are emitted, so a CDB without PDB caps produces no series.
func (c *MemoryCollector) pdbParameters(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT p.inst_id, ct.name, p.name, p.value
		FROM gv$system_parameter p
		JOIN gv$containers ct ON ct.inst_id = p.inst_id AND ct.con_id = p.con_id
		WHERE p.con_id > 2
		  AND p.name IN ('sga_target', 'sga_min_size', 'db_cache_size', 'shared_pool_size',
		                 'pga_aggregate_target', 'pga_aggregate_limit')
		  AND p.value IS NOT NULL AND p.value != '0'
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var pdb, name, value string
		if err := rows.Scan(&instID, &pdb, &name, &value); err != nil {
			return err
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || v == 0 {
			continue
		}
		emit(pdbMemoryParameterBytesDesc, prometheus.GaugeValue, v, strconv.Itoa(instID), pdb, name)
	}
	return rows.Err()
}

type emitFunc func(desc *prometheus.Desc, vt prometheus.ValueType, v float64, labels ...string)

func (c *MemoryCollector) sga(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, component, current_size, oper_count
		FROM gv$sga_dynamic_components
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var component string
		var size, ops float64
		if err := rows.Scan(&instID, &component, &size, &ops); err != nil {
			return err
		}
		id := strconv.Itoa(instID)
		emit(sgaComponentBytesDesc, prometheus.GaugeValue, size, id, component)
		emit(sgaComponentResizeOpsDesc, prometheus.CounterValue, ops, id, component)
	}
	return rows.Err()
}

func (c *MemoryCollector) parameters(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, name, NVL(value, '0')
		FROM gv$parameter
		WHERE name IN ('sga_target', 'sga_max_size', 'pga_aggregate_target',
		               'pga_aggregate_limit', 'memory_target', 'memory_max_target')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var name, value string
		if err := rows.Scan(&instID, &name, &value); err != nil {
			return err
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			continue // not a plain byte count; v$parameter.value is always bytes for these
		}
		emit(memoryParameterBytesDesc, prometheus.GaugeValue, v, strconv.Itoa(instID), name)
	}
	return rows.Err()
}

func (c *MemoryCollector) pga(ctx context.Context, db *sql.DB, emit emitFunc) error {
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, name, value
		FROM gv$pgastat
		WHERE name IN ('total PGA allocated', 'total PGA inuse',
		               'total freeable PGA memory', 'maximum PGA allocated',
		               'over allocation count')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var name string
		var value float64
		if err := rows.Scan(&instID, &name, &value); err != nil {
			return err
		}
		id := strconv.Itoa(instID)
		if name == "over allocation count" {
			emit(pgaOverAllocationDesc, prometheus.CounterValue, value, id)
			continue
		}
		if stat, ok := pgaStats[name]; ok {
			emit(pgaBytesDesc, prometheus.GaugeValue, value, id, stat)
		}
	}
	return rows.Err()
}

// advice re-emits the cached advisor rows, refreshing them when older than
// adviceInterval. A failed refresh keeps serving the previous rows (if any)
// and reports the error so oracle_scrape_collector_success shows it.
func (c *MemoryCollector) advice(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	var err error
	if c.adviceCache == nil || time.Since(c.adviceAt) >= adviceInterval {
		var fresh []prometheus.Metric
		fresh, err = queryAdvice(ctx, db)
		if err == nil {
			c.adviceCache = fresh
			c.adviceAt = time.Now()
		}
	}
	for _, m := range c.adviceCache {
		ch <- m
	}
	return err
}

func queryAdvice(ctx context.Context, db *sql.DB) ([]prometheus.Metric, error) {
	out := []prometheus.Metric{}
	seen := map[string]bool{}
	add := func(desc *prometheus.Desc, v float64, labels ...string) {
		key := desc.String() + "\x00" + strings.Join(labels, "\x00")
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v, labels...))
	}

	// sga_size is in MB. Empty when sga_target = 0 (manual SGA or AMM).
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, TO_CHAR(sga_size_factor, 'FM990.0999'),
		       sga_size * 1048576, estd_db_time_factor, estd_physical_reads
		FROM gv$sga_target_advice
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var instID int
		var factor string
		var size, dbTimeFactor, reads float64
		if err := rows.Scan(&instID, &factor, &size, &dbTimeFactor, &reads); err != nil {
			rows.Close()
			return nil, err
		}
		id := strconv.Itoa(instID)
		add(sgaAdviceSizeDesc, size, id, factor)
		add(sgaAdviceDBTimeFactorDesc, dbTimeFactor, id, factor)
		add(sgaAdvicePhysicalReadsDesc, reads, id, factor)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `
		SELECT inst_id, TO_CHAR(pga_target_factor, 'FM990.0999'),
		       pga_target_for_estimate, estd_pga_cache_hit_percentage, estd_overalloc_count
		FROM gv$pga_target_advice
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var factor string
		var size, hit, overalloc float64
		if err := rows.Scan(&instID, &factor, &size, &hit, &overalloc); err != nil {
			return nil, err
		}
		id := strconv.Itoa(instID)
		add(pgaAdviceSizeDesc, size, id, factor)
		add(pgaAdviceCacheHitDesc, hit, id, factor)
		add(pgaAdviceOverallocDesc, overalloc, id, factor)
	}
	return out, rows.Err()
}
