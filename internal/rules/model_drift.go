package rules

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"ariga.io/atlas/sql/mysql"
	"ariga.io/atlas/sql/postgres"
	"ariga.io/atlas/sql/schema"
	"ariga.io/atlas/sql/sqlite"

	"github.com/mokevnin/schemalens/internal/dialect"
	"github.com/mokevnin/schemalens/internal/finding"
	"github.com/mokevnin/schemalens/internal/manifest"
)

// The rules below ask whether queries built from the model run at all against
// the database: every table and column the model names exists, and every column
// an INSERT must fill is one the model knows.
const (
	MissingTable           = "missing-table"
	MissingColumn          = "missing-column"
	UnmappedRequiredColumn = "unmapped-required-column"
)

const olderModelText = "Checked with the model of the release that is already running against a database with the new migrations, " +
	"it finds a migration that breaks that release during a rolling deployment or after a rollback. "

func init() {
	register(Rule{
		ID:       MissingTable,
		Dialects: dialect.All,
		Explain: Explanation{
			Why: "Every query on a model whose table does not exist fails. The table was never migrated, or a migration dropped or renamed it while a model still maps to it. " +
				olderModelText,
			Fix:       "Regenerate the migration from the model and apply it, or remove the model. If the model is the one of a running release, keep the table until no running release maps to it.",
			Exception: "A table that something else creates at run time, such as a partition or a temporary table. A model mapped to a view is not reported.",
		},
		CheckDB: checkMissingTable,
	})
	register(Rule{
		ID:       MissingColumn,
		Dialects: dialect.All,
		Explain: Explanation{
			Why: "Queries built from the model name the column, so reads and writes of the whole table fail, not only those of the one field. The column was never migrated, or a migration dropped or renamed it while a model still maps to it. " +
				olderModelText,
			Fix:       "Regenerate the migration from the model and apply it, or remove the field. If the model is the one of a running release, remove the field in one release and drop the column in a later one; replace a rename by a new column.",
			Exception: "A field the application never sends to the database, when the adapter cannot tell.",
		},
		Check: checkMissingColumn,
	})
	register(Rule{
		ID:       UnmappedRequiredColumn,
		Dialects: dialect.All,
		Explain: Explanation{
			Why: "The column is NOT NULL and has no default, and the model does not know it, so every INSERT built from the model fails. " +
				olderModelText,
			Fix:       "Add the field to the model, or give the column a default, make it nullable or drop it. If the model is the one of a running release, add the column as nullable or with a default, and tighten it in a later release.",
			Exception: "A column that a trigger fills, or a table this model only reads.",
		},
		Check: checkUnmappedRequiredColumn,
	})
}

func checkMissingTable(ctx context.Context, in Input) ([]finding.Finding, error) {
	if in.Manifest == nil || in.Realm == nil {
		return nil, nil
	}
	var out []finding.Finding
	var views map[string]bool
	for _, mt := range in.Manifest.Tables {
		schemaName := mt.Schema
		if s := findSchema(in.Realm, mt.Schema); s != nil {
			schemaName = s.Name
			if slices.ContainsFunc(s.Tables, func(t *schema.Table) bool { return sameName(in.Dialect, t.Name, mt.Name) }) {
				continue
			}
		} else if mt.Schema == "" {
			continue // several schemas and none named: Unmapped warns, there is nothing to look in
		}
		if views == nil {
			var err error
			if views, err = viewNames(ctx, in); err != nil {
				return nil, err
			}
		}
		if views[mt.Name] {
			continue
		}
		out = append(out, finding.Finding{
			Rule:    MissingTable,
			Object:  finding.Object{Schema: schemaName, Table: mt.Name},
			Message: fmt.Sprintf("the model maps to table %q, but the database has no such table", mt.Name),
			Fix: fmt.Sprintf("Create table %q: regenerate the migration from the model and apply it. "+
				"If a migration removed the table on purpose, remove the model first, and drop the table once no running release maps to it.", mt.Name),
			Source: mt.Source,
		})
	}
	return out, nil
}

func checkMissingColumn(in Input) []finding.Finding {
	var out []finding.Finding
	for _, mt := range modelTables(in) {
		for _, mc := range mt.Model.Columns {
			if slices.ContainsFunc(mt.DB.Columns, func(c *schema.Column) bool { return sameName(in.Dialect, c.Name, mc.Name) }) {
				continue
			}
			out = append(out, finding.Finding{
				Rule:    MissingColumn,
				Object:  finding.Object{Schema: mt.Schema, Table: mt.DB.Name, Column: mc.Name},
				Message: fmt.Sprintf("the model has column %q in table %q, but the table has no such column", mc.Name, mt.DB.Name),
				Fix: fmt.Sprintf("Add column %q to table %q: regenerate the migration from the model and apply it. "+
					"If a migration removed the column on purpose, remove the field from the model first, and drop the column once no running release uses it.", mc.Name, mt.DB.Name),
				Source: sourceOf(mt.Model, mc),
			})
		}
	}
	return out
}

func checkUnmappedRequiredColumn(in Input) []finding.Finding {
	var out []finding.Finding
	tables := modelTables(in)
	seen := map[*schema.Table]bool{}
	for _, mt := range tables {
		if seen[mt.DB] {
			continue
		}
		seen[mt.DB] = true
		// Several models may map to one table, each to a part of it.
		var known []string
		for _, other := range tables {
			if other.DB == mt.DB {
				known = append(known, modelColumnNames(other.Model)...)
			}
		}
		for _, c := range mt.DB.Columns {
			if !insertMustFill(mt, c) ||
				slices.ContainsFunc(known, func(n string) bool { return sameName(in.Dialect, n, c.Name) }) {
				continue
			}
			out = append(out, finding.Finding{
				Rule:    UnmappedRequiredColumn,
				Object:  finding.Object{Schema: mt.Schema, Table: mt.DB.Name, Column: c.Name},
				Message: fmt.Sprintf("column %q of table %q is NOT NULL and has no default, but the model does not have it, so an INSERT from the model fails", c.Name, mt.DB.Name),
				Fix: fmt.Sprintf("Add a field for column %q to the model of table %q. "+
					"If the model is older than the column, give the column a default or make it nullable until no running release lacks it.", c.Name, mt.DB.Name),
				Source: mt.Model.Source,
			})
		}
	}
	return out
}

// modelColumnNames returns every column the model names, the primary key
// included: a manifest may list a key column only there.
func modelColumnNames(t manifest.Table) []string {
	out := slices.Clone(t.PrimaryKey)
	for _, c := range t.Columns {
		out = append(out, c.Name)
	}
	return out
}

// insertMustFill reports whether an INSERT that leaves c out fails: the column
// is NOT NULL and the engine has no value of its own for it.
func insertMustFill(mt modelTable, c *schema.Column) bool {
	if c.Type.Null || c.Default != nil {
		return false
	}
	switch t := c.Type.Type.(type) {
	case *postgres.SerialType:
		return false
	case *schema.IntegerType:
		// SQLite: an INTEGER PRIMARY KEY is the rowid and fills itself.
		if strings.EqualFold(t.T, "integer") && slices.Equal(primaryKeyColumns(mt.DB), []string{c.Name}) {
			return false
		}
	}
	return !slices.ContainsFunc(c.Attrs, func(a schema.Attr) bool {
		switch a.(type) {
		case *schema.GeneratedExpr, *postgres.Identity, *mysql.AutoIncrement, *sqlite.AutoIncrement:
			return true
		}
		return false
	})
}

// sameName compares identifiers the way the engine does. PostgreSQL reports
// them exactly as stored; in MySQL and SQLite column names ignore case, and a
// table that differs only by case is a naming question, not a missing table.
func sameName(d dialect.Dialect, a, b string) bool {
	if d == dialect.Postgres {
		return a == b
	}
	return strings.EqualFold(a, b)
}

// viewNames returns the views of the inspected schema. Inspection returns
// tables only, and a model may map to a view.
func viewNames(ctx context.Context, in Input) (map[string]bool, error) {
	var objs []catalogObject
	var err error
	switch in.Dialect {
	case dialect.Postgres:
		_, objs, err = postgresObjects(ctx, in.DB, false)
	case dialect.MySQL:
		_, objs, err = mysqlObjects(ctx, in.DB)
	case dialect.SQLite:
		objs, err = sqliteObjects(ctx, in.DB)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, o := range objs {
		if o.kind == "view" {
			out[o.name] = true
		}
	}
	return out, nil
}
