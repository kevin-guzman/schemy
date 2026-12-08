package dataclone

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

type Progress func(schema, table string, rows int64)

type table struct {
	oid          uint32
	schema       string
	name         string
	columns      []string
	dependencies []uint32
}

func Run(ctx context.Context, sourceURL, targetURL, mode string, progress Progress) (int64, error) {
	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return 0, fmt.Errorf("connect to clone source: %w", err)
	}
	defer source.Close(context.Background())
	target, err := pgx.Connect(ctx, targetURL)
	if err != nil {
		return 0, fmt.Errorf("connect to clone target: %w", err)
	}
	defer target.Close(context.Background())
	if err := ensureDifferentDatabases(ctx, source, target); err != nil {
		return 0, err
	}

	sourceTx, err := source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, fmt.Errorf("begin source snapshot: %w", err)
	}
	defer sourceTx.Rollback(context.Background())
	targetTx, err := target.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin target transaction: %w", err)
	}
	defer targetTx.Rollback(context.Background())

	tables, err := inspectTables(ctx, sourceTx)
	if err != nil {
		return 0, err
	}
	if len(tables) == 0 {
		return 0, fmt.Errorf("clone source has no user tables")
	}
	if err := validateTarget(ctx, targetTx, tables); err != nil {
		return 0, err
	}
	ordered, err := dependencyOrder(tables)
	if err != nil {
		return 0, err
	}
	if _, err := targetTx.Exec(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		return 0, fmt.Errorf("defer target constraints: %w", err)
	}
	if mode == "replace" {
		if err := truncate(ctx, targetTx, ordered); err != nil {
			return 0, err
		}
	}

	var total int64
	for _, tbl := range ordered {
		rows, err := copyTable(ctx, sourceTx, targetTx, tbl)
		if err != nil {
			return 0, err
		}
		total += rows
		if progress != nil {
			progress(tbl.schema, tbl.name, rows)
		}
	}
	if err := updateSequences(ctx, targetTx, ordered); err != nil {
		return 0, err
	}
	if err := sourceTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("close source snapshot: %w", err)
	}
	if err := targetTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit cloned data: %w", err)
	}
	return total, nil
}

func ensureDifferentDatabases(ctx context.Context, source, target *pgx.Conn) error {
	type identity struct {
		database string
		address  string
		port     int
	}
	read := func(conn *pgx.Conn) (identity, error) {
		var value identity
		err := conn.QueryRow(ctx, `
SELECT current_database(), COALESCE(inet_server_addr()::text, ''), COALESCE(inet_server_port(), 0)`,
		).Scan(&value.database, &value.address, &value.port)
		return value, err
	}
	sourceID, err := read(source)
	if err != nil {
		return fmt.Errorf("identify clone source: %w", err)
	}
	targetID, err := read(target)
	if err != nil {
		return fmt.Errorf("identify clone target: %w", err)
	}
	if sourceID == targetID {
		return fmt.Errorf("clone source and target resolve to the same PostgreSQL database")
	}
	return nil
}

func inspectTables(ctx context.Context, tx pgx.Tx) ([]table, error) {
	rows, err := tx.Query(ctx, `
SELECT c.oid, n.nspname, c.relname
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND NOT c.relispartition
  AND n.nspname NOT LIKE 'pg_%'
  AND n.nspname NOT IN ('information_schema', 'schemy', 'atlas_schema_revisions')
ORDER BY n.nspname, c.relname`)
	if err != nil {
		return nil, fmt.Errorf("list source tables: %w", err)
	}
	defer rows.Close()
	var tables []table
	byOID := make(map[uint32]*table)
	for rows.Next() {
		var tbl table
		if err := rows.Scan(&tbl.oid, &tbl.schema, &tbl.name); err != nil {
			return nil, fmt.Errorf("read source table: %w", err)
		}
		tables = append(tables, tbl)
		byOID[tbl.oid] = &tables[len(tables)-1]
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source tables: %w", err)
	}
	// Rebuild pointers because append may have moved the slice backing array.
	for i := range tables {
		byOID[tables[i].oid] = &tables[i]
		columns, err := tableColumns(ctx, tx, tables[i].oid)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			return nil, fmt.Errorf("source table %s has no copyable columns", qualified(tables[i]))
		}
		tables[i].columns = columns
	}
	deps, err := tx.Query(ctx, `SELECT conrelid, confrelid FROM pg_constraint WHERE contype = 'f'`)
	if err != nil {
		return nil, fmt.Errorf("inspect source foreign keys: %w", err)
	}
	defer deps.Close()
	for deps.Next() {
		var child, parent uint32
		if err := deps.Scan(&child, &parent); err != nil {
			return nil, fmt.Errorf("read source foreign key: %w", err)
		}
		if child != parent && byOID[child] != nil && byOID[parent] != nil {
			byOID[child].dependencies = append(byOID[child].dependencies, parent)
		}
	}
	if err := deps.Err(); err != nil {
		return nil, fmt.Errorf("inspect source foreign keys: %w", err)
	}
	return tables, nil
}

func tableColumns(ctx context.Context, tx pgx.Tx, oid uint32) ([]string, error) {
	rows, err := tx.Query(ctx, `
SELECT attname
FROM pg_attribute
WHERE attrelid = $1 AND attnum > 0 AND NOT attisdropped AND attgenerated = ''
ORDER BY attnum`, oid)
	if err != nil {
		return nil, fmt.Errorf("inspect source columns: %w", err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, fmt.Errorf("read source column: %w", err)
		}
		columns = append(columns, column)
	}
	return columns, rows.Err()
}

func validateTarget(ctx context.Context, tx pgx.Tx, tables []table) error {
	for _, tbl := range tables {
		var oid uint32
		err := tx.QueryRow(ctx, `
SELECT c.oid
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p')`, tbl.schema, tbl.name).Scan(&oid)
		if err != nil {
			return fmt.Errorf("target table %s does not exist: %w", qualified(tbl), err)
		}
		columns, err := tableColumns(ctx, tx, oid)
		if err != nil {
			return err
		}
		if strings.Join(columns, "\x00") != strings.Join(tbl.columns, "\x00") {
			return fmt.Errorf("source and target columns differ for table %s", qualified(tbl))
		}
	}
	return nil
}

func dependencyOrder(tables []table) ([]table, error) {
	byOID := make(map[uint32]table, len(tables))
	remaining := make(map[uint32]int, len(tables))
	children := make(map[uint32][]uint32)
	for _, tbl := range tables {
		byOID[tbl.oid] = tbl
		remaining[tbl.oid] = 0
		seen := make(map[uint32]bool)
		for _, parent := range tbl.dependencies {
			if !seen[parent] {
				seen[parent] = true
				remaining[tbl.oid]++
				children[parent] = append(children[parent], tbl.oid)
			}
		}
	}
	var ready []uint32
	for oid, count := range remaining {
		if count == 0 {
			ready = append(ready, oid)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return qualified(byOID[ready[i]]) < qualified(byOID[ready[j]]) })
	ordered := make([]table, 0, len(tables))
	for len(ready) > 0 {
		oid := ready[0]
		ready = ready[1:]
		ordered = append(ordered, byOID[oid])
		for _, child := range children[oid] {
			remaining[child]--
			if remaining[child] == 0 {
				ready = append(ready, child)
			}
		}
		sort.Slice(ready, func(i, j int) bool { return qualified(byOID[ready[i]]) < qualified(byOID[ready[j]]) })
	}
	if len(ordered) != len(tables) {
		return nil, fmt.Errorf("foreign key cycle detected; cloning cyclic tables is not supported yet")
	}
	return ordered, nil
}

func truncate(ctx context.Context, tx pgx.Tx, tables []table) error {
	names := make([]string, len(tables))
	for i, tbl := range tables {
		names[i] = pgx.Identifier{tbl.schema, tbl.name}.Sanitize()
	}
	_, err := tx.Exec(ctx, "TRUNCATE TABLE "+strings.Join(names, ", ")+" RESTART IDENTITY")
	if err != nil {
		return fmt.Errorf("truncate target tables without CASCADE: %w", err)
	}
	return nil
}

func copyTable(ctx context.Context, source, target pgx.Tx, tbl table) (int64, error) {
	columns := make([]string, len(tbl.columns))
	for i, column := range tbl.columns {
		columns[i] = pgx.Identifier{column}.Sanitize()
	}
	name := pgx.Identifier{tbl.schema, tbl.name}.Sanitize()
	columnList := strings.Join(columns, ", ")
	toSQL := "COPY (SELECT " + columnList + " FROM " + name + ") TO STDOUT"
	fromSQL := "COPY " + name + " (" + columnList + ") FROM STDIN"
	reader, writer := io.Pipe()
	sourceResult := make(chan error, 1)
	go func() {
		_, err := source.Conn().PgConn().CopyTo(ctx, writer, toSQL)
		_ = writer.CloseWithError(err)
		sourceResult <- err
	}()
	result, targetErr := target.Conn().PgConn().CopyFrom(ctx, reader, fromSQL)
	_ = reader.CloseWithError(targetErr)
	sourceErr := <-sourceResult
	if sourceErr != nil {
		return 0, fmt.Errorf("read source table %s: %w", qualified(tbl), sourceErr)
	}
	if targetErr != nil {
		return 0, fmt.Errorf("copy target table %s: %w", qualified(tbl), targetErr)
	}
	return result.RowsAffected(), nil
}

func updateSequences(ctx context.Context, tx pgx.Tx, tables []table) error {
	for _, tbl := range tables {
		rows, err := tx.Query(ctx, `
SELECT a.attname, pg_get_serial_sequence(format('%I.%I', n.nspname, c.relname), a.attname)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid
WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped
  AND pg_get_serial_sequence(format('%I.%I', n.nspname, c.relname), a.attname) IS NOT NULL`, tbl.schema, tbl.name)
		if err != nil {
			return fmt.Errorf("inspect sequences for %s: %w", qualified(tbl), err)
		}
		type sequence struct{ column, name string }
		var sequences []sequence
		for rows.Next() {
			var item sequence
			if err := rows.Scan(&item.column, &item.name); err != nil {
				rows.Close()
				return fmt.Errorf("read sequence for %s: %w", qualified(tbl), err)
			}
			sequences = append(sequences, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, seq := range sequences {
			query := "SELECT max(" + pgx.Identifier{seq.column}.Sanitize() + ") FROM " + pgx.Identifier{tbl.schema, tbl.name}.Sanitize()
			var maximum *int64
			if err := tx.QueryRow(ctx, query).Scan(&maximum); err != nil {
				return fmt.Errorf("read sequence value for %s: %w", qualified(tbl), err)
			}
			if maximum == nil {
				continue
			}
			if _, err := tx.Exec(ctx, "SELECT setval($1::regclass, $2, true)", seq.name, *maximum); err != nil {
				return fmt.Errorf("update sequence %s: %w", seq.name, err)
			}
		}
	}
	return nil
}

func qualified(tbl table) string { return tbl.schema + "." + tbl.name }
