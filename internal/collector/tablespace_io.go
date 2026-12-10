package collector

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	tablespaceIOReadsDesc = prometheus.NewDesc(
		"oracle_tablespace_io_reads_total",
		"Physical reads for the tablespace on this instance since instance startup",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
	tablespaceIOWritesDesc = prometheus.NewDesc(
		"oracle_tablespace_io_writes_total",
		"Physical writes for the tablespace on this instance since instance startup",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
	tablespaceIOReadBytesDesc = prometheus.NewDesc(
		"oracle_tablespace_io_read_bytes_total",
		"Physical bytes read for the tablespace on this instance since instance startup",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
	tablespaceIOWriteBytesDesc = prometheus.NewDesc(
		"oracle_tablespace_io_write_bytes_total",
		"Physical bytes written for the tablespace on this instance since instance startup",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
	tablespaceIOReadTimeDesc = prometheus.NewDesc(
		"oracle_tablespace_io_read_time_centiseconds_total",
		"Cumulative time spent on reads for the tablespace on this instance since instance startup, in centiseconds",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
	tablespaceIOWriteTimeDesc = prometheus.NewDesc(
		"oracle_tablespace_io_write_time_centiseconds_total",
		"Cumulative time spent on writes for the tablespace on this instance since instance startup, in centiseconds",
		[]string{"inst_id", "pdb", "tablespace"}, nil,
	)
)

type TablespaceIOCollector struct {
	isCDB bool
}

func (c *TablespaceIOCollector) Name() string { return "tablespace_io" }

func (c *TablespaceIOCollector) Update(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	if c.isCDB {
		return c.updateCDB(ctx, db, ch)
	}
	return c.updateNonCDB(ctx, db, ch)
}

// updateCDB unions gv$filestat (permanent datafiles, joined to CDB_DATA_FILES) with
// gv$tempstat (tempfiles, joined to CDB_TEMP_FILES) — v$filestat only ever covers
// permanent datafiles, so without this union TEMP tablespaces never appear. Both
// join v$containers for the PDB name, grouping by instance and tablespace.
// v$filestat/v$tempstat are instance-scoped (each RAC instance only tracks I/O it
// issued itself), so gv$ + inst_id is required — plain v$filestat would only
// reflect whichever instance the exporter happened to be connected to. Block
// size is derived per-file from gv$datafile/gv$tempfile (bigfile tablespaces can differ).
func (c *TablespaceIOCollector) updateCDB(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			inst_id,
			con_name,
			tablespace_name,
			SUM(phyrds),
			SUM(phywrts),
			SUM(phyblkrd  * block_size),
			SUM(phyblkwrt * block_size),
			SUM(readtim),
			SUM(writetim)
		FROM (
			SELECT fs.inst_id, con.name AS con_name, f.tablespace_name,
				fs.phyrds, fs.phywrts, fs.phyblkrd, fs.phyblkwrt, d.block_size, fs.readtim, fs.writetim
			FROM gv$filestat fs
			JOIN CDB_DATA_FILES f
				ON  fs.file#  = f.file_id
				AND fs.con_id = f.con_id
			JOIN gv$datafile d
				ON  fs.file#   = d.file#
				AND fs.con_id  = d.con_id
				AND fs.inst_id = d.inst_id
			JOIN v$containers con
				ON  fs.con_id = con.con_id
			UNION ALL
			SELECT ts.inst_id, con.name AS con_name, f.tablespace_name,
				ts.phyrds, ts.phywrts, ts.phyblkrd, ts.phyblkwrt, tf.block_size, ts.readtim, ts.writetim
			FROM gv$tempstat ts
			JOIN CDB_TEMP_FILES f
				ON  ts.file#  = f.file_id
				AND ts.con_id = f.con_id
			JOIN gv$tempfile tf
				ON  ts.file#   = tf.file#
				AND ts.con_id  = tf.con_id
				AND ts.inst_id = tf.inst_id
			JOIN v$containers con
				ON  ts.con_id = con.con_id
		)
		GROUP BY inst_id, con_name, tablespace_name
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var instID int
		var pdb, name string
		var reads, writes, readBytes, writeBytes, readTime, writeTime float64
		if err := rows.Scan(&instID, &pdb, &name, &reads, &writes, &readBytes, &writeBytes, &readTime, &writeTime); err != nil {
			return err
		}
		emitTablespaceIO(ch, instID, pdb, name, reads, writes, readBytes, writeBytes, readTime, writeTime)
	}
	return rows.Err()
}

// updateNonCDB unions gv$filestat (permanent datafiles, joined to dba_data_files)
// with gv$tempstat (tempfiles, joined to dba_temp_files) — see updateCDB for why
// the union is needed and why gv$/inst_id is required on RAC. pdb label is set to
// "" for non-CDB targets.
func (c *TablespaceIOCollector) updateNonCDB(ctx context.Context, db *sql.DB, ch chan<- prometheus.Metric) error {
	rows, err := db.QueryContext(ctx, `
		SELECT
			inst_id,
			tablespace_name,
			SUM(phyrds),
			SUM(phywrts),
			SUM(phyblkrd  * block_size),
			SUM(phyblkwrt * block_size),
			SUM(readtim),
			SUM(writetim)
		FROM (
			SELECT fs.inst_id, f.tablespace_name,
				fs.phyrds, fs.phywrts, fs.phyblkrd, fs.phyblkwrt, d.block_size, fs.readtim, fs.writetim
			FROM gv$filestat fs
			JOIN dba_data_files f ON fs.file# = f.file_id
			JOIN gv$datafile d    ON fs.file# = d.file# AND fs.inst_id = d.inst_id
			UNION ALL
			SELECT ts.inst_id, f.tablespace_name,
				ts.phyrds, ts.phywrts, ts.phyblkrd, ts.phyblkwrt, tf.block_size, ts.readtim, ts.writetim
			FROM gv$tempstat ts
			JOIN dba_temp_files f ON ts.file# = f.file_id
			JOIN gv$tempfile tf   ON ts.file# = tf.file# AND ts.inst_id = tf.inst_id
		)
		GROUP BY inst_id, tablespace_name
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var instID int
		var name string
		var reads, writes, readBytes, writeBytes, readTime, writeTime float64
		if err := rows.Scan(&instID, &name, &reads, &writes, &readBytes, &writeBytes, &readTime, &writeTime); err != nil {
			return err
		}
		emitTablespaceIO(ch, instID, "", name, reads, writes, readBytes, writeBytes, readTime, writeTime)
	}
	return rows.Err()
}

func emitTablespaceIO(ch chan<- prometheus.Metric, instID int, pdb, name string, reads, writes, readBytes, writeBytes, readTime, writeTime float64) {
	labels := []string{strconv.Itoa(instID), pdb, name}
	ch <- prometheus.MustNewConstMetric(tablespaceIOReadsDesc, prometheus.CounterValue, reads, labels...)
	ch <- prometheus.MustNewConstMetric(tablespaceIOWritesDesc, prometheus.CounterValue, writes, labels...)
	ch <- prometheus.MustNewConstMetric(tablespaceIOReadBytesDesc, prometheus.CounterValue, readBytes, labels...)
	ch <- prometheus.MustNewConstMetric(tablespaceIOWriteBytesDesc, prometheus.CounterValue, writeBytes, labels...)
	ch <- prometheus.MustNewConstMetric(tablespaceIOReadTimeDesc, prometheus.CounterValue, readTime, labels...)
	ch <- prometheus.MustNewConstMetric(tablespaceIOWriteTimeDesc, prometheus.CounterValue, writeTime, labels...)
}
