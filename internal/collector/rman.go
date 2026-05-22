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
		"Average elapsed seconds of the last RMAN backup set",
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
		SELECT
		  device_type,
		  backup_type,
		  NVL(TO_CHAR(incremental_level), '') AS incremental_level,
		  ROUND((SYSDATE - MAX(completion_time)) * 86400) AS age_seconds,
		  ROUND(AVG(elapsed_seconds))            AS duration_seconds
		FROM v$backup_set_details
		WHERE status = 'A'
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
