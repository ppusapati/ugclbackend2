package reports

import (
	"strings"
	"testing"
	"time"

	"p9e.in/ugcl/models"
)

// seedTableReferences primes tableReferencesCache so lookups never hit the database.
func seedTableReferences(t *testing.T, schema, table string, refs map[string]referenceTarget) {
	t.Helper()
	key := tableReferencesKey(schema, table)
	tableReferencesCache.mu.Lock()
	tableReferencesCache.entries[key] = cachedTableReferences{refs: refs, expiresAt: time.Now().Add(time.Hour)}
	tableReferencesCache.mu.Unlock()
	t.Cleanup(func() {
		tableReferencesCache.mu.Lock()
		delete(tableReferencesCache.entries, key)
		tableReferencesCache.mu.Unlock()
	})
}

func TestDiscoverReferences(t *testing.T) {
	columns := schemaColumnTypes{
		"attendance_sessions": {
			"id": "uuid", "user_id": "uuid", "site_id": "uuid", "session_id": "uuid",
			"device_id": "text", "status": "text", "created_by": "text", "legacy_id": "integer",
		},
		"stock_moves":   {"id": "uuid", "item_id": "text", "category_id": "uuid", "start_node_id": "uuid", "warehouse_id": "uuid"},
		"users":         {"id": "uuid", "name": "character varying", "email": "character varying", "password_hash": "character varying"},
		"sites":         {"id": "uuid", "name": "text", "deleted_at": "timestamp with time zone"},
		"items":         {"id": "uuid", "code": "text"},
		"categories":    {"id": "uuid", "title": "text"},
		"nodes":         {"id": "uuid", "label": "text"},
		"warehouses":    {"id": "bigint", "name": "text"}, // integer key: not safe to guess
		"legacies":      {"id": "uuid", "name": "text"},
		"no_label_rows": {"id": "uuid", "secret": "text"},
	}

	t.Run("conventions on a system table", func(t *testing.T) {
		refs := discoverReferences("tenant_a", "attendance_sessions", columns, nil)
		assertRef(t, refs, "user_id", referenceTarget{Schema: "tenant_a", Table: "users", KeyColumn: "id", LabelColumn: "name"})
		assertRef(t, refs, "site_id", referenceTarget{Schema: "tenant_a", Table: "sites", KeyColumn: "id", LabelColumn: "name"})
		// created_by is text holding a UUID: compared as text.
		assertRef(t, refs, "created_by", referenceTarget{Schema: "tenant_a", Table: "users", KeyColumn: "id", LabelColumn: "name", CompareAsText: true})
		for _, column := range []string{"id", "status", "device_id", "session_id", "legacy_id"} {
			if target, ok := refs[column]; ok {
				t.Errorf("%s should not resolve, got %+v", column, target)
			}
		}
	})

	t.Run("new tables resolve without code changes", func(t *testing.T) {
		refs := discoverReferences("tenant_a", "stock_moves", columns, nil)
		assertRef(t, refs, "item_id", referenceTarget{Schema: "tenant_a", Table: "items", KeyColumn: "id", LabelColumn: "code", CompareAsText: true})
		assertRef(t, refs, "category_id", referenceTarget{Schema: "tenant_a", Table: "categories", KeyColumn: "id", LabelColumn: "title"})
		assertRef(t, refs, "start_node_id", referenceTarget{Schema: "tenant_a", Table: "nodes", KeyColumn: "id", LabelColumn: "label"})
		if target, ok := refs["warehouse_id"]; ok {
			t.Errorf("integer-keyed target must not be guessed by convention, got %+v", target)
		}
	})

	t.Run("foreign key wins over convention and allows any key type", func(t *testing.T) {
		fks := []foreignKeyRef{
			{Column: "user_id", TargetTable: "legacies", TargetColumn: "id"},
			{Column: "warehouse_id", TargetTable: "warehouses", TargetColumn: "id"},
			{Column: "status", TargetTable: "no_label_rows", TargetColumn: "id"},
		}
		refs := discoverReferences("tenant_a", "stock_moves", schemaColumnTypes{
			"stock_moves":   {"id": "uuid", "user_id": "uuid", "warehouse_id": "bigint", "status": "uuid"},
			"users":         columns["users"],
			"legacies":      columns["legacies"],
			"warehouses":    columns["warehouses"],
			"no_label_rows": columns["no_label_rows"],
		}, fks)
		assertRef(t, refs, "user_id", referenceTarget{Schema: "tenant_a", Table: "legacies", KeyColumn: "id", LabelColumn: "name", ViaForeignKey: true})
		assertRef(t, refs, "warehouse_id", referenceTarget{Schema: "tenant_a", Table: "warehouses", KeyColumn: "id", LabelColumn: "name", ViaForeignKey: true})
		if target, ok := refs["status"]; ok {
			t.Errorf("target without a display column must not resolve, got %+v", target)
		}
	})

	t.Run("label never comes from other columns", func(t *testing.T) {
		refs := discoverReferences("tenant_a", "attendance_sessions", columns, nil)
		for column, target := range refs {
			allowed := false
			for _, label := range referenceLabelColumns {
				allowed = allowed || target.LabelColumn == label
			}
			if !allowed {
				t.Errorf("%s resolves to label column %q outside the allowed list", column, target.LabelColumn)
			}
		}
	})
}

func assertRef(t *testing.T, refs map[string]referenceTarget, column string, want referenceTarget) {
	t.Helper()
	got, ok := refs[column]
	if !ok {
		t.Errorf("%s: no reference found, want %+v", column, want)
		return
	}
	if got != want {
		t.Errorf("%s: got %+v, want %+v", column, got, want)
	}
}

func TestReferenceLabelResolution(t *testing.T) {
	re := &ReportEngine{}
	sessions := `"tenant_a"."attendance_sessions"`
	seedViewColumns(t, sessions, "id", "user_id", "created_by")
	seedTableReferences(t, "tenant_a", "attendance_sessions", map[string]referenceTarget{
		"user_id":    {Schema: "tenant_a", Table: "users", KeyColumn: "id", LabelColumn: "name"},
		"created_by": {Schema: "tenant_a", Table: "users", KeyColumn: "id", LabelColumn: "name", CompareAsText: true},
	})
	sourceTables := map[string]string{"sessions": sessions}

	got, err := re.resolveColumnRef(sourceTables, "sessions", "user_id__label")
	if err != nil || got != `"_ref_sessions_user_id"."name"` {
		t.Errorf("user_id__label = %q, %v", got, err)
	}

	got, err = re.resolveColumnRef(sourceTables, "sessions", "site_id__label")
	if err != nil || !strings.HasPrefix(got, "NULL::text") {
		t.Errorf("unresolvable reference should degrade to NULL, got %q, %v", got, err)
	}

	for _, fieldName := range []string{"user_id'--__label", "user id__label"} {
		if _, err := re.resolveColumnRef(sourceTables, "sessions", fieldName); err == nil {
			t.Errorf("resolveColumnRef accepted unsafe field name %q", fieldName)
		}
	}

	joins := re.collectRequiredJoins(sourceTables,
		[]models.ReportField{{FieldName: "user_id__label", DataSource: "sessions"}},
		[]models.ReportFilter{{FieldName: "created_by__label", DataSource: "sessions"}},
		[]models.ReportGrouping{{FieldName: "user_id__label", DataSource: "sessions"}},
		nil,
	)
	wantJoins := []string{
		`LEFT JOIN "tenant_a"."users" AS "_ref_sessions_created_by" ON "_ref_sessions_created_by"."id"::text = "sessions"."created_by"::text`,
		`LEFT JOIN "tenant_a"."users" AS "_ref_sessions_user_id" ON "_ref_sessions_user_id"."id" = "sessions"."user_id"`,
	}
	gotJoins := sortedJoinClauses(joins)
	if strings.Join(gotJoins, "\n") != strings.Join(wantJoins, "\n") {
		t.Errorf("joins:\n%s\nwant:\n%s", strings.Join(gotJoins, "\n"), strings.Join(wantJoins, "\n"))
	}
}

func TestReferenceJoinAliasStaysWithinIdentifierLimit(t *testing.T) {
	long := strings.Repeat("a", 40)
	first := referenceJoinAlias(long, long+"_x")
	second := referenceJoinAlias(long, long+"_y")
	if len(first) > 63 || len(second) > 63 || first == second {
		t.Errorf("long aliases must be distinct and at most 63 bytes: %q, %q", first, second)
	}
	if got := referenceJoinAlias("sessions", "user_id"); got != "_ref_sessions_user_id" {
		t.Errorf("short alias = %q", got)
	}
}

func TestReferenceFieldLabel(t *testing.T) {
	for _, tt := range []struct{ label, column, want string }{
		{"User ID", "user_id", "User"},
		{"Uploaded By ID", "uploaded_by_id", "Uploaded By"},
		{"Created By", "created_by", "Created By (Name)"},
		{"", "item_id", "item"},
	} {
		if got := referenceFieldLabel(tt.label, tt.column); got != tt.want {
			t.Errorf("referenceFieldLabel(%q, %q) = %q, want %q", tt.label, tt.column, got, tt.want)
		}
	}
}
