package collector

import (
	"context"
	"database/sql"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	rmanAgeDesc = prometheus.NewDesc(
		"oracle_rman_backup_age_seconds",
		"Seconds since the last completed RMAN backup set",
		[]string{"device_type", "backup_type", "incremental_level"}, nil,
	)
	rmanDurationDesc = prometheus.NewDesc(
		"oracle_rman_backup_duration_seconds",
		"Elapsed seconds of the most recent RMAN backup set",
		[]string{"device_type", "backup_type", "incremental_level"}, nil,
	)
)

var backupTypeLabel = map[string]string{
	"D": "full",
	"I": "incremental",
	"L": "archivelog",
}

type RmanCollector struct {
	isCDB bool
}

func (c *RmanCollector) Name() string { return "rman" }

// rmanQueryNonCDB is used for non-CDB databases (including 11g, which has no v$pdbs).
// Age for datafile backups is measured from the minimum checkpoint time across all
// datafiles in the most recent job, which is the oldest SCN the backup needs redo from.
// Archivelog age is the minimum across threads (RAC-safe).
const rmanQueryNonCDB = `
	WITH db_backup AS (
	  SELECT
	    bsd.device_type,
	    bsd.backup_type,
	    bsd.incremental_level,
	    bsd.session_key,
	    MIN(bdf.checkpoint_time)                                          AS min_ckp_time,
	    ROUND((MAX(bsd.completion_time) - MIN(bsd.start_time)) * 86400)  AS duration_seconds,
	    MAX(bsd.completion_time)                                          AS job_end
	  FROM v$backup_set_details bsd
	  JOIN v$backup_datafile bdf
	    ON bdf.set_stamp = bsd.set_stamp AND bdf.set_count = bsd.set_count AND bdf.file# > 0
	  WHERE bsd.status = 'A'
	    AND bsd.backup_type IN ('D', 'I')
	  GROUP BY bsd.device_type, bsd.backup_type, bsd.incremental_level, bsd.session_key
	),
	arch_age AS (
	  SELECT device_type, MIN(thread_max_time) AS age_time
	  FROM (
	    SELECT bsd.device_type, brl.thread#, MAX(brl.next_time) AS thread_max_time
	    FROM v$backup_set_details bsd
	    JOIN v$backup_redolog brl ON brl.set_stamp = bsd.set_stamp AND brl.set_count = bsd.set_count
	    WHERE bsd.status = 'A'
	    GROUP BY bsd.device_type, brl.thread#
	  ) GROUP BY device_type
	),
	arch_dur AS (
	  SELECT device_type,
	    ROUND((MAX(completion_time) - MIN(start_time)) * 86400) AS duration_seconds,
	    MAX(completion_time) AS job_end
	  FROM v$backup_set_details
	  WHERE status = 'A' AND backup_type = 'L'
	  GROUP BY device_type, session_key
	)
	SELECT
	  device_type,
	  CASE backup_type WHEN 'D' THEN 'D' ELSE 'I' END AS backup_type,
	  NVL(TO_CHAR(incremental_level), '')              AS incremental_level,
	  ROUND((SYSDATE - MIN(min_ckp_time) KEEP (DENSE_RANK LAST ORDER BY job_end)) * 86400) AS age_seconds,
	  MAX(duration_seconds) KEEP (DENSE_RANK LAST ORDER BY job_end)                        AS duration_seconds
	FROM db_backup
	GROUP BY device_type, backup_type, incremental_level
	UNION ALL
	SELECT aa.device_type, 'L', '',
	  ROUND((SYSDATE - aa.age_time) * 86400),
	  MAX(ad.duration_seconds) KEEP (DENSE_RANK LAST ORDER BY ad.job_end)
	FROM arch_age aa JOIN arch_dur ad ON ad.device_type = aa.device_type
	GROUP BY aa.device_type, aa.age_time`

// rmanQueryCDB extends rmanQueryNonCDB with a v$pdbs join to exclude files from
// closed or read-only PDBs, whose checkpoints are frozen and would otherwise
// make every job appear as old as the PDB was last open.
const rmanQueryCDB = `
	WITH db_backup AS (
	  SELECT
	    bsd.device_type,
	    bsd.backup_type,
	    bsd.incremental_level,
	    bsd.session_key,
	    MIN(bdf.checkpoint_time)                                          AS min_ckp_time,
	    ROUND((MAX(bsd.completion_time) - MIN(bsd.start_time)) * 86400)  AS duration_seconds,
	    MAX(bsd.completion_time)                                          AS job_end
	  FROM v$backup_set_details bsd
	  JOIN v$backup_datafile bdf
	    ON bdf.set_stamp = bsd.set_stamp AND bdf.set_count = bsd.set_count AND bdf.file# > 0
	  LEFT JOIN v$pdbs p ON p.con_id = bdf.con_id
	  WHERE bsd.status = 'A'
	    AND bsd.backup_type IN ('D', 'I')
	    AND (bdf.con_id <= 1 OR p.open_mode = 'READ WRITE')
	  GROUP BY bsd.device_type, bsd.backup_type, bsd.incremental_level, bsd.session_key
	),
	arch_age AS (
	  SELECT device_type, MIN(thread_max_time) AS age_time
	  FROM (
	    SELECT bsd.device_type, brl.thread#, MAX(brl.next_time) AS thread_max_time
	    FROM v$backup_set_details bsd
	    JOIN v$backup_redolog brl ON brl.set_stamp = bsd.set_stamp AND brl.set_count = bsd.set_count
	    WHERE bsd.status = 'A'
	    GROUP BY bsd.device_type, brl.thread#
	  ) GROUP BY device_type
	),
	arch_dur AS (
	  SELECT device_type,
	    ROUND((MAX(completion_time) - MIN(start_time)) * 86400) AS duration_seconds,
	    MAX(completion_time) AS job_end
	  FROM v$backup_set_details
	  WHERE status = 'A' AND backup_type = 'L'
	  GROUP BY device_type, session_key
	)
	SELECT
	  device_type,
	  CASE backup_type WHEN 'D' THEN 'D' ELSE 'I' END AS backup_type,
	  NVL(TO_CHAR(incremental_level), '')              AS incremental_level,
	  ROUND((SYSDATE - MIN(min_ckp_time) KEEP (DENSE_RANK LAST ORDER BY job_end)) * 86400) AS age_seconds,
	  MAX(duration_seconds) KEEP (DENSE_RANK LAST ORDER BY job_end)                        AS duration_seconds
	FROM db_backup
	GROUP BY device_type, backup_type, incremental_level
	UNION ALL
	SELECT aa.device_type, 'L', '',
	  ROUND((SYSDATE - aa.age_time) * 86400),
	  MAX(ad.duration_seconds) KEEP (DENSE_RANK LAST ORDER BY ad.job_end)
	FROM arch_age aa JOIN arch_dur ad ON ad.device_type = aa.device_type
	GROUP BY aa.device_type, aa.age_time`

func (c *RmanCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	query := rmanQueryNonCDB
	if c.isCDB {
		query = rmanQueryCDB
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var deviceType, backupType, level string
		var age, duration float64
		if err := rows.Scan(&deviceType, &backupType, &level, &age, &duration); err != nil {
			return err
		}
		if label, ok := backupTypeLabel[backupType]; ok {
			backupType = label
		}
		ch <- prometheus.MustNewConstMetric(rmanAgeDesc, prometheus.GaugeValue, age, deviceType, backupType, level)
		ch <- prometheus.MustNewConstMetric(rmanDurationDesc, prometheus.GaugeValue, duration, deviceType, backupType, level)
	}
	return rows.Err()
}
