package reports

import (
	"fmt"
	"hash/fnv"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

// Reference columns hold the ID of a row in another table, e.g.
// attendance_sessions.user_id → users.id. Selected as-is they show up in
// reports as UUIDs. This file resolves such columns generically, so every data
// source — today's system tables and any added later — can show the referenced
// row's display label through a virtual "<column>__label" field, with no
// per-column code:
//
//  1. A foreign key constraint on the column names the target table and key.
//  2. Otherwise the column name does, by convention: user_id, actor_id,
//     created_by, uploaded_by_id, … → users; <entity>_id → <entity>s
//     (item_id → items, category_id → categories, business_vertical_id →
//     business_verticals). A convention match also needs the target's id to be
//     a uuid: UUIDs are unique across tables, so a wrong guess finds no row and
//     shows nothing, instead of the wrong row's name as integer ids could.
//
// Either way the target must be a table in the same (tenant) schema as the
// source, and the label is read only from a fixed list of display columns, so
// a report can never pull other columns of the referenced table (e.g.
// users.password_hash).

// referenceLabelSuffix marks a virtual field that shows the label of the row a
// column references: "user_id__label" is the name of the user in user_id.
const referenceLabelSuffix = "__label"

// referenceLabelColumns are the only columns a reference label is read from,
// in order of preference.
var referenceLabelColumns = []string{"name", "full_name", "display_name", "title", "label", "code"}

// userReferenceColumns are column names that hold a user ID without the name
// saying "user". Columns ending in _by or _by_id (created_by, uploaded_by_id)
// are treated the same way.
var userReferenceColumns = map[string]bool{
	"user_id": true, "actor_id": true, "owner_id": true, "assignee_id": true,
	"assigned_to": true, "approver_id": true, "reviewer_id": true,
}

// referenceTarget is the table and columns a reference column points at.
type referenceTarget struct {
	Schema      string
	Table       string
	KeyColumn   string
	LabelColumn string
	// CompareAsText is set when the source and key column types differ (e.g. a
	// text column holding a UUID), so the join compares both as text.
	CompareAsText bool
	ViaForeignKey bool
}

// foreignKeyRef is one single-column foreign key of a source table.
type foreignKeyRef struct {
	Column       string `gorm:"column:column_name"`
	TargetTable  string `gorm:"column:target_table"`
	TargetColumn string `gorm:"column:target_column"`
}

// schemaColumnTypes maps table → column → data_type (as information_schema
// reports it: "uuid", "text", "character varying", ...), all lower case.
type schemaColumnTypes map[string]map[string]string

// discoverReferences returns, for each column of sourceTable that references
// a row of another table with a display column, that target. It is pure so
// the rules can be tested without a database.
func discoverReferences(schema, sourceTable string, columns schemaColumnTypes, foreignKeys []foreignKeyRef) map[string]referenceTarget {
	sourceTable = strings.ToLower(sourceTable)
	sourceColumns := columns[sourceTable]
	refs := make(map[string]referenceTarget)

	for _, fk := range foreignKeys {
		column := strings.ToLower(fk.Column)
		table := strings.ToLower(fk.TargetTable)
		key := strings.ToLower(fk.TargetColumn)
		if _, done := refs[column]; done || !sqlIdentifierPattern.MatchString(table) || !sqlIdentifierPattern.MatchString(key) {
			continue
		}
		label := pickReferenceLabelColumn(columns[table], key)
		if label == "" {
			continue
		}
		refs[column] = referenceTarget{
			Schema: schema, Table: table, KeyColumn: key, LabelColumn: label,
			CompareAsText: sourceColumns[column] != columns[table][key],
			ViaForeignKey: true,
		}
	}

	for column, columnType := range sourceColumns {
		if _, done := refs[column]; done || !isReferenceValueType(columnType) {
			continue
		}
		for _, table := range conventionReferenceTables(column) {
			if table == sourceTable && column == "id" {
				continue
			}
			targetColumns := columns[table]
			if targetColumns["id"] != "uuid" {
				continue
			}
			label := pickReferenceLabelColumn(targetColumns, "id")
			if label == "" {
				continue
			}
			refs[column] = referenceTarget{
				Schema: schema, Table: table, KeyColumn: "id", LabelColumn: label,
				CompareAsText: columnType != "uuid",
			}
			break
		}
	}
	return refs
}

// conventionReferenceTables returns the tables a column name suggests it
// references, most likely first.
func conventionReferenceTables(column string) []string {
	column = strings.ToLower(column)
	if userReferenceColumns[column] || strings.HasSuffix(column, "_by") || strings.HasSuffix(column, "_by_id") {
		return []string{"users"}
	}
	base, ok := strings.CutSuffix(column, "_id")
	if !ok || base == "" {
		return nil
	}
	candidates := pluralCandidates(base)
	// "start_node_id" → nodes, "parent_task_id" → tasks.
	if i := strings.LastIndex(base, "_"); i >= 0 && i < len(base)-1 {
		candidates = append(candidates, pluralCandidates(base[i+1:])...)
	}
	return candidates
}

func pluralCandidates(noun string) []string {
	candidates := []string{noun + "s", noun + "es"}
	if strings.HasSuffix(noun, "y") {
		candidates = append(candidates, strings.TrimSuffix(noun, "y")+"ies")
	}
	return append(candidates, noun)
}

func pickReferenceLabelColumn(targetColumns map[string]string, keyColumn string) string {
	for _, candidate := range referenceLabelColumns {
		if candidate != keyColumn && targetColumns[candidate] != "" {
			return candidate
		}
	}
	return ""
}

// isReferenceValueType reports whether a column of this type can hold a
// row ID worth resolving by convention.
func isReferenceValueType(dataType string) bool {
	switch dataType {
	case "uuid", "text", "character varying":
		return true
	}
	return false
}

// referenceJoinAlias names the join that resolves dataSource.column. Postgres
// truncates identifiers past 63 bytes, which could make two aliases collide,
// so long ones are replaced by a hash.
func referenceJoinAlias(dataSource, column string) string {
	alias := "_ref_" + dataSource + "_" + column
	if len(alias) <= 63 {
		return alias
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(dataSource + "." + column))
	return fmt.Sprintf("_ref_%016x", h.Sum64())
}

// referenceFieldLabel is the builder label of a reference's label field:
// "User ID" → "User", "Created By" → "Created By (Name)".
func referenceFieldLabel(columnLabel, column string) string {
	label := strings.TrimSpace(columnLabel)
	if label == "" {
		label = strings.ReplaceAll(column, "_", " ")
	}
	lower := strings.ToLower(label)
	if strings.HasSuffix(lower, " id") && len(label) > 3 {
		return strings.TrimSpace(label[:len(label)-3])
	}
	return label + " (Name)"
}

// --- loading & caching -------------------------------------------------------

type cachedTableReferences struct {
	refs      map[string]referenceTarget
	expiresAt time.Time
}

var tableReferencesCache = struct {
	mu      sync.Mutex
	entries map[string]cachedTableReferences
}{entries: make(map[string]cachedTableReferences)}

type cachedSchemaColumnTypes struct {
	columns   schemaColumnTypes
	expiresAt time.Time
}

var schemaColumnTypesCache = struct {
	mu      sync.Mutex
	entries map[string]cachedSchemaColumnTypes
}{entries: make(map[string]cachedSchemaColumnTypes)}

func tableReferencesKey(schema, table string) string {
	return strings.ToLower(schema + "." + table)
}

// tableReferences returns the reference columns of schema.table, cached for
// reportEngineMetadataCacheTTL. The key includes the schema, so one tenant's
// result never serves another.
func (re *ReportEngine) tableReferences(schema, table string) map[string]referenceTarget {
	key := tableReferencesKey(schema, table)

	tableReferencesCache.mu.Lock()
	if entry, ok := tableReferencesCache.entries[key]; ok && time.Now().Before(entry.expiresAt) {
		tableReferencesCache.mu.Unlock()
		return entry.refs
	}
	tableReferencesCache.mu.Unlock()

	if re.db == nil || !sqlIdentifierPattern.MatchString(schema) || !sqlIdentifierPattern.MatchString(table) {
		return nil
	}

	columns, err := re.schemaColumnTypes(schema)
	if err != nil {
		log.Printf("[REPORT ENGINE] reference lookup: %v", err)
		return nil
	}
	var foreignKeys []foreignKeyRef
	if err := re.db.Raw(`
		SELECT a.attname AS column_name, tc.relname AS target_table, ta.attname AS target_column
		FROM pg_constraint c
		JOIN pg_class sc ON sc.oid = c.conrelid
		JOIN pg_namespace sn ON sn.oid = sc.relnamespace
		JOIN pg_class tc ON tc.oid = c.confrelid
		JOIN pg_namespace tn ON tn.oid = tc.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
		JOIN pg_attribute ta ON ta.attrelid = c.confrelid AND ta.attnum = c.confkey[1]
		WHERE c.contype = 'f'
		  AND cardinality(c.conkey) = 1
		  AND sn.nspname = ? AND sc.relname = ?
		  AND tn.nspname = sn.nspname`, schema, table).Scan(&foreignKeys).Error; err != nil {
		log.Printf("[REPORT ENGINE] reference lookup: foreign keys of %s.%s: %v", schema, table, err)
		return nil
	}

	refs := discoverReferences(schema, table, columns, foreignKeys)
	tableReferencesCache.mu.Lock()
	tableReferencesCache.entries[key] = cachedTableReferences{refs: refs, expiresAt: time.Now().Add(reportEngineMetadataCacheTTL)}
	tableReferencesCache.mu.Unlock()
	return refs
}

func (re *ReportEngine) schemaColumnTypes(schema string) (schemaColumnTypes, error) {
	key := strings.ToLower(schema)
	schemaColumnTypesCache.mu.Lock()
	if entry, ok := schemaColumnTypesCache.entries[key]; ok && time.Now().Before(entry.expiresAt) {
		schemaColumnTypesCache.mu.Unlock()
		return entry.columns, nil
	}
	schemaColumnTypesCache.mu.Unlock()

	var rows []struct {
		TableName  string `gorm:"column:table_name"`
		ColumnName string `gorm:"column:column_name"`
		DataType   string `gorm:"column:data_type"`
	}
	if err := re.db.Raw(`SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = ?`, schema).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load column types for schema %s: %w", schema, err)
	}
	columns := make(schemaColumnTypes)
	for _, row := range rows {
		table := strings.ToLower(row.TableName)
		if columns[table] == nil {
			columns[table] = make(map[string]string)
		}
		columns[table][strings.ToLower(row.ColumnName)] = strings.ToLower(row.DataType)
	}

	schemaColumnTypesCache.mu.Lock()
	schemaColumnTypesCache.entries[key] = cachedSchemaColumnTypes{columns: columns, expiresAt: time.Now().Add(reportEngineMetadataCacheTTL)}
	schemaColumnTypesCache.mu.Unlock()
	return columns, nil
}

// splitQualifiedTable splits a resolved data source table such as
// `"tenant_a"."attendance_sessions"` into its schema and table names.
func splitQualifiedTable(qualified string) (schema, table string, ok bool) {
	parts := strings.SplitN(qualified, ".", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	schema, table = strings.Trim(parts[0], `"`), strings.Trim(parts[1], `"`)
	if !sqlIdentifierPattern.MatchString(schema) || !sqlIdentifierPattern.MatchString(table) {
		return "", "", false
	}
	return schema, table, true
}

// lookupReference returns what dataSource.column references, if anything.
func (re *ReportEngine) lookupReference(sourceTables map[string]string, dataSource, column string) (referenceTarget, bool) {
	qualified, ok := sourceTables[strings.ToLower(strings.TrimSpace(dataSource))]
	if !ok {
		return referenceTarget{}, false
	}
	schema, table, ok := splitQualifiedTable(qualified)
	if !ok {
		return referenceTarget{}, false
	}
	target, ok := re.tableReferences(schema, table)[strings.ToLower(strings.TrimSpace(column))]
	return target, ok
}

// referenceLabelRef is the SQL expression for a "<column>__label" field: the
// label column of the join collectRequiredJoins adds for it. A reference that
// no longer resolves (the column or target table changed) yields NULL, like a
// stale field, so saved reports keep running.
func (re *ReportEngine) referenceLabelRef(sourceTables map[string]string, dataSource, column string) (string, error) {
	safeSource, err := re.safeIdentifier(dataSource)
	if err != nil {
		return "", err
	}
	safeColumn, err := re.safeIdentifier(column)
	if err != nil {
		return "", err
	}
	target, ok := re.lookupReference(sourceTables, safeSource, safeColumn)
	if !ok {
		log.Printf("[REPORT ENGINE] %s.%s does not reference a known table — substituting NULL", safeSource, safeColumn)
		return fmt.Sprintf("NULL::text /* unresolved reference: %s.%s */", safeSource, safeColumn), nil
	}
	return re.quoteIdentifier(referenceJoinAlias(safeSource, safeColumn)) + "." + re.quoteIdentifier(target.LabelColumn), nil
}

// referenceJoinClause is the LEFT JOIN that brings in the row dataSource.column
// references. Every identifier in it comes from the catalog or has passed
// safeIdentifier.
func (re *ReportEngine) referenceJoinClause(target referenceTarget, dataSource, column string) string {
	alias := re.quoteIdentifier(referenceJoinAlias(dataSource, column))
	key := alias + "." + re.quoteIdentifier(target.KeyColumn)
	source := re.quoteIdentifier(dataSource) + "." + re.quoteIdentifier(column)
	if target.CompareAsText {
		key += "::text"
		source += "::text"
	}
	return fmt.Sprintf("LEFT JOIN %s.%s AS %s ON %s = %s",
		re.quoteIdentifier(target.Schema), re.quoteIdentifier(target.Table), alias, key, source)
}

// withReferenceLabelFields returns the builder fields of a table with a
// "<column>__label" field after each column that references another table's
// row, e.g. "User" (the user's name) after attendance_sessions.user_id.
func withReferenceLabelFields(db *gorm.DB, tableName string, fields []map[string]interface{}) []map[string]interface{} {
	schema, err := currentSchemaName(db)
	if err != nil {
		return fields
	}
	refs := NewReportEngine(db).tableReferences(schema, strings.ToLower(tableName))
	if len(refs) == 0 {
		return fields
	}

	out := make([]map[string]interface{}, 0, len(fields)+len(refs))
	for _, field := range fields {
		out = append(out, field)
		column, _ := field["column_name"].(string)
		if _, ok := refs[strings.ToLower(column)]; !ok {
			continue
		}
		label, _ := field["label"].(string)
		name := column + referenceLabelSuffix
		out = append(out, map[string]interface{}{
			"id":          name,
			"label":       referenceFieldLabel(label, column),
			"type":        "text",
			"dataType":    "text",
			"source":      "system",
			"column_name": name,
		})
	}
	return out
}

// fieldDefMaps converts FieldDef lists to the map form the builder endpoints use.
func fieldDefMaps(defs []FieldDef) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(defs))
	for _, def := range defs {
		out = append(out, map[string]interface{}{
			"id": def.ID, "label": def.Label, "type": def.Type, "dataType": def.DataType,
			"source": def.Source, "column_name": def.ColumnName,
		})
	}
	return out
}

// sortedJoinClauses returns join clauses in a stable order, so the same
// report always produces the same SQL.
func sortedJoinClauses(joins map[string]string) []string {
	keys := make([]string, 0, len(joins))
	for key := range joins {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	clauses := make([]string, 0, len(keys))
	for _, key := range keys {
		clauses = append(clauses, joins[key])
	}
	return clauses
}
