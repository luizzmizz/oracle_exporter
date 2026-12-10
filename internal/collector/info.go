package collector

import (
	"context"
	"database/sql"
	"log/slog"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	instanceInfoDesc = prometheus.NewDesc(
		"oracle_instance_info",
		"Oracle instance metadata; value is uptime in seconds",
		[]string{"inst_id", "instance_name", "version", "status", "is_cdb"}, nil,
	)
	pdbInfoDesc = prometheus.NewDesc(
		"oracle_pdb_info",
		"Oracle PDB state (1 = present)",
		[]string{"pdb", "open_mode", "restricted"}, nil,
	)
	sqlpatchInfoDesc = prometheus.NewDesc(
		"oracle_sqlpatch_info",
		"Oracle SQL patch history (1 = applied)",
		[]string{"patch_id", "description", "status", "action", "action_time"}, nil,
	)
	patchInstalledDesc = prometheus.NewDesc(
		"oracle_patch_installed",
		"Currently installed Oracle patches. Value is 1. type=ru|sqlpatch|binary.",
		[]string{"patch_id", "description", "type", "ru_version"}, nil,
	)
)

type InfoCollector struct {
	isCDB bool
}

func NewInfoCollector(isCDB bool) *InfoCollector {
	return &InfoCollector{isCDB: isCDB}
}

func (c *InfoCollector) Name() string { return "info" }

func (c *InfoCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	if err := c.collectInstances(ctx, db, ch); err != nil {
		return err
	}
	if c.isCDB {
		if err := c.collectPDBs(ctx, db, ch); err != nil {
			slog.Warn("pdb info collection failed", "err", err)
		}
	}
	if err := c.collectSQLPatch(ctx, db, ch); err != nil {
		slog.Warn("sqlpatch info collection failed", "err", err)
	}
	if err := c.collectInstalledPatches(ctx, db, ch); err != nil {
		slog.Warn("patch inventory collection failed", "err", err)
	}
	return nil
}

func (c *InfoCollector) collectInstances(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	isCDB := "false"
	if c.isCDB {
		isCDB = "true"
	}
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, instance_name, version, LOWER(status),
		       ROUND((SYSDATE - startup_time) * 86400)
		FROM gv$instance
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var instID int
		var name, version, status string
		var uptime float64
		if err := rows.Scan(&instID, &name, &version, &status, &uptime); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(instanceInfoDesc, prometheus.GaugeValue, uptime,
			strconv.Itoa(instID), name, version, status, isCDB)
	}
	return rows.Err()
}

func (c *InfoCollector) collectPDBs(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT name, open_mode, NVL(restricted, 'NO')
		FROM v$pdbs
		WHERE name != 'PDB$SEED'
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, openMode, restricted string
		if err := rows.Scan(&name, &openMode, &restricted); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(pdbInfoDesc, prometheus.GaugeValue, 1,
			name, openMode, restricted)
	}
	return rows.Err()
}

func (c *InfoCollector) collectInstalledPatches(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TO_CHAR(s.patch_id), SUBSTR(s.description, 1, 200), 'ru', TO_CHAR(r.ru_version)
		FROM dba_registry_sqlpatch s
		JOIN dba_registry_sqlpatch_ru_info r ON s.patch_id = r.patch_id
		WHERE s.action = 'APPLY' AND s.status = 'SUCCESS'
		  AND s.action_time = (
		      SELECT MAX(s2.action_time) FROM dba_registry_sqlpatch s2
		      JOIN dba_registry_sqlpatch_ru_info r2 ON s2.patch_id = r2.patch_id
		      WHERE s2.action = 'APPLY' AND s2.status = 'SUCCESS'
		  )
		UNION ALL
		SELECT TO_CHAR(s.patch_id), SUBSTR(s.description, 1, 200), 'sqlpatch', ''
		FROM (
		    SELECT patch_id, description, action,
		           ROW_NUMBER() OVER (PARTITION BY patch_id ORDER BY action_time DESC) rn
		    FROM dba_registry_sqlpatch
		    WHERE status = 'SUCCESS'
		      AND patch_id NOT IN (SELECT patch_id FROM dba_registry_sqlpatch_ru_info)
		) s
		WHERE s.rn = 1 AND s.action = 'APPLY'
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var patchID, description, patchType, ruVersion string
		if err := rows.Scan(&patchID, &description, &patchType, &ruVersion); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(patchInstalledDesc, prometheus.GaugeValue, 1,
			patchID, description, patchType, ruVersion)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// Best-effort: binary patches present in opatch but absent from dba_registry_sqlpatch.
	if err := c.collectBinaryPatches(ctx, db, ch); err != nil {
		slog.Warn("opatch inventory unavailable, binary patches skipped", "err", err)
	}
	return nil
}

func (c *InfoCollector) collectBinaryPatches(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TO_CHAR(x.patch_id), SUBSTR(x.patch_description, 1, 200)
		FROM XMLTABLE('/patches/patch' PASSING DBMS_QOPATCH.GET_OPATCH_LIST
		    COLUMNS patch_id          NUMBER        PATH 'patchID',
		             patch_description VARCHAR2(200) PATH 'patchDescription') x
		WHERE x.patch_id NOT IN (SELECT patch_id FROM dba_registry_sqlpatch)
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var patchID, description string
		if err := rows.Scan(&patchID, &description); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(patchInstalledDesc, prometheus.GaugeValue, 1,
			patchID, description, "binary", "")
	}
	return rows.Err()
}

func (c *InfoCollector) collectSQLPatch(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT TO_CHAR(patch_id),
		       SUBSTR(description, 1, 200),
		       LOWER(status),
		       LOWER(action),
		       TO_CHAR(action_time, 'YYYY-MM-DD HH24:MI:SS')
		FROM dba_registry_sqlpatch
		ORDER BY action_time
	`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var patchID, description, status, action, actionTime string
		if err := rows.Scan(&patchID, &description, &status, &action, &actionTime); err != nil {
			return err
		}
		ch <- prometheus.MustNewConstMetric(sqlpatchInfoDesc, prometheus.GaugeValue, 1,
			patchID, description, status, action, actionTime)
	}
	return rows.Err()
}
