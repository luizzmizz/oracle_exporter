package collector

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// ResourceLimitCollector exposes gv$resource_limit: current and high-water
// utilisation of instance resources against their limits. The two that matter
// for alerting are `sessions` and `processes` (the Nagios DBSessionUsage /
// DBProcessUsage checks); the rest are cheap (~20 rows per instance) and can
// be trimmed with include/exclude on resource_name.
//
// limit_value is a string: 'UNLIMITED' (or an unparseable value) emits no
// oracle_resource_limit series for that resource, so usage % queries simply
// return nothing instead of dividing by a fake number.

var (
	resourceCurrentDesc = prometheus.NewDesc(
		"oracle_resource_current_utilization",
		"Current utilisation of an instance resource (gv$resource_limit.current_utilization)",
		[]string{"inst_id", "resource"}, nil,
	)
	resourceMaxDesc = prometheus.NewDesc(
		"oracle_resource_max_utilization",
		"Highest utilisation of an instance resource since startup (gv$resource_limit.max_utilization)",
		[]string{"inst_id", "resource"}, nil,
	)
	resourceLimitDesc = prometheus.NewDesc(
		"oracle_resource_limit",
		"Limit of an instance resource (gv$resource_limit.limit_value); absent when UNLIMITED",
		[]string{"inst_id", "resource"}, nil,
	)
)

type ResourceLimitCollector struct {
	filter *Filter
}

func (c *ResourceLimitCollector) Name() string { return "resource_limit" }

func (c *ResourceLimitCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT inst_id, resource_name, current_utilization, max_utilization, TRIM(limit_value)
		FROM gv$resource_limit
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	seen := map[string]bool{}
	for rows.Next() {
		var instID int
		var name, limit string
		var current, max float64
		if err := rows.Scan(&instID, &name, &current, &max, &limit); err != nil {
			return err
		}
		if !c.filter.Allow(name) {
			continue
		}
		id := strconv.Itoa(instID)
		key := id + "\x00" + name
		if seen[key] {
			continue
		}
		seen[key] = true

		ch <- prometheus.MustNewConstMetric(resourceCurrentDesc, prometheus.GaugeValue, current, id, name)
		ch <- prometheus.MustNewConstMetric(resourceMaxDesc, prometheus.GaugeValue, max, id, name)
		if v, err := strconv.ParseFloat(strings.TrimSpace(limit), 64); err == nil {
			ch <- prometheus.MustNewConstMetric(resourceLimitDesc, prometheus.GaugeValue, v, id, name)
		}
	}
	return rows.Err()
}
