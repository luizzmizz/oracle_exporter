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

type RmanCollector struct{}

func (c *RmanCollector) Name() string { return "rman" }

func (c *RmanCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		WITH job_stats AS (
		  SELECT
		    bsd.device_type,
		    bsd.backup_type,
		    bsd.incremental_level,
		    bsd.session_key,
		    MIN(bsd.start_time)                                              AS job_start,
		    MAX(bsd.completion_time)                                         AS job_end,
		    ROUND((MAX(bsd.completion_time) - MIN(bsd.start_time)) * 86400) AS job_duration_seconds,
		    COUNT(bdf.file#)                                                 AS datafile_count
		  FROM v$backup_set_details bsd
		  LEFT JOIN v$backup_datafile bdf
		    ON bdf.set_stamp = bsd.set_stamp
		   AND bdf.set_count = bsd.set_count
		   AND bdf.file# > 0
		  WHERE bsd.status = 'A'
		  GROUP BY bsd.device_type, bsd.backup_type, bsd.incremental_level, bsd.session_key
		)
		SELECT
		  device_type,
		  backup_type,
		  NVL(TO_CHAR(incremental_level), '') AS incremental_level,
		  ROUND((SYSDATE - MAX(job_end)) * 86400)                            AS age_seconds,
		  MAX(job_duration_seconds) KEEP (DENSE_RANK LAST ORDER BY job_end)  AS duration_seconds
		FROM job_stats
		WHERE backup_type != 'D' OR datafile_count > 0
		GROUP BY device_type, backup_type, incremental_level
	`)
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
