package mysql

import (
	"slices"
	"strings"

	core "github.com/selectDb/dialect/core"
	mysql "github.com/selectDb/dialect/mysql/parser"

	antlr "github.com/antlr4-go/antlr/v4"
)

// Inspector analyzes SQL statements and extracts structured information.
type Inspector struct {
	dialect  *Dialect
	meta     core.Metadata
	resolver core.Resolver
}

// NewInspector creates a new MySQL statement inspector.
func NewInspector(dialect *Dialect, meta core.Metadata) *Inspector {
	return &Inspector{
		dialect:  dialect,
		meta:     meta,
		resolver: core.Resolver{Meta: meta, Dialect: dialect},
	}
}

// Inspect implements core.SQLDialect.Inspect by delegating to a fresh Inspector.
func (d *Dialect) Inspect(meta core.Metadata, sql string) []core.InspectStatement {
	return NewInspector(d, meta).Inspect(sql)
}

// Inspect parses the SQL and returns one InspectStatement per top-level statement.
func (i *Inspector) Inspect(sql string) []core.InspectStatement {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return nil
	}
	// The MySQL grammar requires a trailing ';'. Add one if missing so single
	// statements without it still parse.
	if !strings.HasSuffix(trimmed, ";") {
		trimmed += ";"
	}

	lexer := i.dialect.CreateLexer(trimmed)
	tokenStream := antlr.NewCommonTokenStream(lexer, 0)
	parser := mysql.NewMySQLParser(tokenStream)
	parser.RemoveErrorListeners()
	lexer.RemoveErrorListeners()
	syntax := core.NewSyntaxErrors()
	parser.AddErrorListener(syntax)

	var queries []mysql.IQueryContext
	if root := parser.Script(); root != nil {
		queries = root.AllQuery()
	}
	if len(queries) == 0 {
		return []core.InspectStatement{core.UnknownStatement()}
	}

	results := make([]core.InspectStatement, 0, len(queries))
	for idx, q := range queries {
		if q == nil {
			continue
		}
		from, to := core.TokenSpan(tokenStream, queries, idx)
		syntax.Cover(q, from, to)

		simple := q.SimpleStatement()
		if simple == nil {
			// BEGIN opens a transaction under its own grammar rule rather than
			// under simpleStatement, so it is read here or not at all.
			if q.BeginWork() != nil {
				results = append(results, core.TransactionStatement())
			}
			// The grammar emits a trailing empty query for the ';' we append.
			continue
		}
		read := core.OrUnknown(i.inspectStatement(simple))

		// INTO OUTFILE writes the server's filesystem, which the four row
		// actions do not cover. The clause is read off the tokens rather than
		// the tree because the spellings that follow a locking clause raise a
		// syntax error here, and error recovery drops the tail with the node.
		read = core.SalvageOrUnreadable(read, syntax, from, to)
		if writesAFile(tokenStream, from, to) || callsHostFunction(tokenStream, from, to) {
			read = core.NestUnderUnknown(read)
		}
		results = append(results, read)
	}

	if syntax.Uncovered() {
		results = append(results, core.UnknownStatement())
	}

	// A subquery was inspected against its own FROM alone, so a name it takes
	// from the statement around it resolved to nothing there. The enclosing
	// relations are in scope here.
	i.resolver.ResolveCorrelated(results, nil)

	return results
}

// writesAFile reports whether the tokens between from and to name a file to
// write. Both spellings follow INTO, and DUMPFILE is non-reserved, so a column
// named dumpfile lexes as the keyword and only the INTO tells them apart.
func writesAFile(tokens *antlr.CommonTokenStream, from, to int) bool {
	all := tokens.GetAllTokens()
	to = core.Clamp(to, 0, len(all))
	from = core.Clamp(from, 0, to)
	for ti := from; ti < to; ti++ {
		switch all[ti].GetTokenType() {
		case mysql.MySQLLexerOUTFILE_SYMBOL, mysql.MySQLLexerDUMPFILE_SYMBOL:
			if core.PrecededBy(all, from, ti, "into") {
				return true
			}
		}
	}
	return false
}

// inspectStatement dispatches based on the SimpleStatement variant.
func (i *Inspector) inspectStatement(stmt mysql.ISimpleStatementContext) *core.InspectStatement {
	if stmt == nil {
		return nil
	}
	// EXPLAIN reports what the server knows about the rows a statement would
	// touch, so it takes the rights that statement takes.
	if util := stmt.UtilityStatement(); util != nil {
		if exp := util.ExplainStatement(); exp != nil {
			return i.inspectExplainable(exp.ExplainableStatement())
		}
	}
	if sel := stmt.SelectStatement(); sel != nil {
		return i.inspectSelectStatement(sel)
	}
	if ins := stmt.InsertStatement(); ins != nil {
		return i.inspectInsert(ins)
	}
	if upd := stmt.UpdateStatement(); upd != nil {
		return i.inspectUpdate(upd)
	}
	if del := stmt.DeleteStatement(); del != nil {
		return i.inspectDelete(del)
	}
	if rep := stmt.ReplaceStatement(); rep != nil {
		return i.inspectReplace(rep)
	}
	if trunc := stmt.TruncateTableStatement(); trunc != nil {
		return i.inspectTruncate(trunc)
	}
	if drop := stmt.DropStatement(); drop != nil {
		return i.inspectDrop(drop)
	}
	if alt := stmt.AlterStatement(); alt != nil {
		return i.inspectAlter(alt)
	}
	if cr := stmt.CreateStatement(); cr != nil {
		return i.inspectCreate(cr)
	}
	// PREPARE names a statement the session runs later by name. Naming it is
	// administration, and the body still reads and writes what it says: manage
	// is not a right to read rows, so EXECUTE cannot be a way around select.
	if prep := stmt.PreparedStatement(); prep != nil {
		read := core.NestUnderUnknown(i.preparedBody(prep)...)
		return &read
	}
	// LOAD DATA reads a file, which the four row actions do not cover, and
	// inserts what it read into the table and the columns it names.
	if load := stmt.LoadStatement(); load != nil {
		read := core.NestUnderUnknown(i.loadTarget(load))
		return &read
	}
	if handler := stmt.HandlerStatement(); handler != nil {
		return i.inspectHandler(handler)
	}
	// A boundary of this session's own transaction. LOCK TABLES and the XA
	// forms share the grammar rule and are not that: a lock blocks other
	// sessions, and an XA transaction can be ended by a session that did not
	// start it. Both keep the floor.
	if txn := stmt.TransactionOrLockingStatement(); txn != nil {
		if txn.TransactionStatement() != nil || txn.SavepointStatement() != nil {
			read := core.TransactionStatement()
			return &read
		}
	}
	// No branch above reads this statement, so it takes manage for whatever it
	// does. The reads nested in it are still reads: manage is not a right to
	// read rows, so each of those tables needs its own select.
	read := core.NestUnderUnknown(i.extractEmbeddedSubqueries(stmt)...)
	return &read
}

// ============================================
// SELECT
// ============================================

// inspectSelectStatement handles MySQL's SelectStatement -> QueryExpression /
// QueryExpressionParens / SelectStatementWithInto.
func (i *Inspector) inspectSelectStatement(stmt mysql.ISelectStatementContext) *core.InspectStatement {
	if qe := stmt.QueryExpression(); qe != nil {
		return i.inspectQueryExpression(qe)
	}
	if qep := stmt.QueryExpressionParens(); qep != nil {
		return i.inspectQueryExpressionParens(qep)
	}
	if into := stmt.SelectStatementWithInto(); into != nil {
		return i.inspectSelectStatementWithInto(into)
	}
	return nil
}

func (i *Inspector) inspectSelectStatementWithInto(ctx mysql.ISelectStatementWithIntoContext) *core.InspectStatement {
	if ctx == nil {
		return nil
	}
	// Descend into any nested QueryExpression we can find on this node.
	var inner *core.InspectStatement
	for _, child := range ctx.GetChildren() {
		switch c := child.(type) {
		case mysql.IQueryExpressionContext:
			inner = i.inspectQueryExpression(c)
		case mysql.ISelectStatementWithIntoContext:
			inner = i.inspectSelectStatementWithInto(c)
		}
		if inner != nil {
			break
		}
	}
	return inner
}

func (i *Inspector) inspectQueryExpressionParens(ctx mysql.IQueryExpressionParensContext) *core.InspectStatement {
	if ctx == nil {
		return nil
	}
	for _, child := range ctx.GetChildren() {
		switch c := child.(type) {
		case mysql.IQueryExpressionContext:
			return i.inspectQueryExpression(c)
		case mysql.IQueryExpressionParensContext:
			return i.inspectQueryExpressionParens(c)
		}
	}
	return nil
}

func (i *Inspector) inspectQueryExpression(qe mysql.IQueryExpressionContext) *core.InspectStatement {
	if qe == nil {
		return nil
	}

	// CTEs defined at the statement level (shared across UNION branches).
	var ctes []core.RelationRef
	var cteSubqueries []core.InspectStatement
	if w := qe.WithClause(); w != nil {
		ctes, cteSubqueries = i.extractCTEsFromWithClause(w)
	}

	cteToSubqueryMap := make(map[string]*core.InspectStatement)
	for idx, cte := range ctes {
		if idx < len(cteSubqueries) {
			cteToSubqueryMap[i.dialect.NormalizeIdentifier(cte.Table)] = &cteSubqueries[idx]
		}
	}

	result := &core.InspectStatement{
		Operation:  core.InspectOpSelect,
		Subqueries: cteSubqueries,
	}

	// Walk the body (which contains UNION/INTERSECT/EXCEPT branches).
	body := qe.QueryExpressionBody()
	parens := qe.QueryExpressionParens()
	if body != nil {
		i.mergeBranchesIntoResult(body, qe, result, ctes, cteSubqueries, cteToSubqueryMap)
	} else if parens != nil {
		if inner := i.inspectQueryExpressionParens(parens); inner != nil {
			result.Outputs = inner.Outputs
			result.Tables = core.MergeInspectTables(result.Tables, inner.Tables)
			result.Fields = core.MergeInspectFields(result.Fields, inner.Fields)
			result.Where = core.MergeInspectFields(result.Where, inner.Where)
			result.Subqueries = append(result.Subqueries, inner.Subqueries...)
		}
	}

	tail := i.extractTailSubqueries(qe)
	i.resolver.DropCTETables(tail, ctes)
	result.Subqueries = append(result.Subqueries, tail...)

	// The branches read the tail against their own relations, which is what
	// resolves a name a derived table gave. A bare name is read again here,
	// against the tables the statement ended up reading, which is what
	// resolves one the derived table passed straight through.
	result.Where = core.MergeInspectFields(result.Where,
		i.tailClauseFields(qe, core.RelationRefsOf(result), core.Scope{}))

	result.Where = core.DistinctTestsProjection(
		core.DedupsRows(qe, compoundOperators, mysql.MySQLParserALL_SYMBOL),
		result.Where, result.Fields)

	return result
}

// extractTailSubqueries collects the subqueries in ORDER BY, which sits after
// every UNION branch rather than inside one. MySQL's LIMIT takes an integer or
// a placeholder, never a subquery, so there is no tail clause beyond it.
func (i *Inspector) extractTailSubqueries(qe mysql.IQueryExpressionContext) []core.InspectStatement {
	if qe == nil {
		return nil
	}
	order := qe.OrderClause()
	if order == nil {
		return nil
	}
	return core.AsFilter(i.extractEmbeddedSubqueries(order))
}

// mergeBranchesIntoResult walks every QueryPrimary inside a QueryExpressionBody
// (and into nested QueryExpressionParens) and merges each branch into result.
func (i *Inspector) mergeBranchesIntoResult(
	body mysql.IQueryExpressionBodyContext,
	tail mysql.IQueryExpressionContext,
	result *core.InspectStatement,
	ctes []core.RelationRef,
	cteSubqueries []core.InspectStatement,
	cteToSubqueryMap map[string]*core.InspectStatement,
) {
	tookOutputs := false
	for _, child := range body.GetChildren() {
		var branch *core.InspectStatement
		switch c := child.(type) {
		case *mysql.QueryPrimaryContext:
			branch = i.inspectQueryPrimary(c, tail, ctes, cteSubqueries, cteToSubqueryMap)
		case *mysql.QueryExpressionParensContext:
			branch = i.inspectQueryExpressionParens(c)
		}
		if branch == nil {
			continue
		}
		if !tookOutputs {
			result.Outputs = branch.Outputs
			tookOutputs = true
		}
		result.Tables = core.MergeInspectTables(result.Tables, branch.Tables)
		result.Fields = core.MergeInspectFields(result.Fields, branch.Fields)
		result.Where = core.MergeInspectFields(result.Where, branch.Where)
		result.Subqueries = append(result.Subqueries, branch.Subqueries...)
	}
}

// inspectQueryPrimary handles a single QueryPrimary (a QuerySpecification, a
// TableValueConstructor, or an ExplicitTable).
func (i *Inspector) inspectQueryPrimary(
	prim mysql.IQueryPrimaryContext,
	tail mysql.IQueryExpressionContext,
	ctes []core.RelationRef,
	cteSubqueries []core.InspectStatement,
	cteToSubqueryMap map[string]*core.InspectStatement,
) *core.InspectStatement {
	if prim == nil {
		return nil
	}
	// TABLE t1 is SELECT * FROM t1, and it reaches none of the target-list path.
	if explicit := prim.ExplicitTable(); explicit != nil {
		return i.inspectTableShorthand(explicit.TableRef())
	}
	// A VALUES list reads no table of its own, but the server evaluates every
	// subquery in its rows.
	if values := prim.TableValueConstructor(); values != nil {
		return &core.InspectStatement{Operation: core.InspectOpSelect, Subqueries: i.extractEmbeddedSubqueries(values)}
	}
	spec := prim.QuerySpecification()
	if spec == nil {
		return nil
	}

	relationRefs, subqueryColumns := i.extractRelationRefs(spec)

	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}

	where, whereSubqueries := i.extractWhereFields(spec, relationRefs, scope)

	// A derived table reading a CTE reports it as a table of its own, and it is
	// not one out here. The drop mutates what it is given, so the subqueries go
	// in one slice and the from ones are read back as its prefix.
	fromSubqueries := i.extractFromSubqueries(core.TreeOrNil(spec.FromClause()))
	subqueries := slices.Concat(fromSubqueries, whereSubqueries,
		i.extractSelectListSubqueries(spec), i.extractBranchClauseSubqueries(spec))
	i.resolver.DropCTETables(subqueries, ctes)
	fromSubqueries = subqueries[:len(fromSubqueries)]

	allSubqueries := slices.Concat(cteSubqueries, fromSubqueries)

	fields := i.extractSelectFieldsWithResolution(spec, relationRefs, ctes, subqueryColumns, allSubqueries, cteToSubqueryMap)

	tables := i.resolver.Tables(relationRefs, scope)
	for _, sub := range allSubqueries {
		tables = core.MergeInspectTables(tables, sub.Tables)
	}

	where = core.MergeInspectFields(where, i.branchClauseFields(spec, relationRefs, scope, fields))
	where = core.MergeInspectFields(where, i.fromFields(core.TreeOrNil(spec.FromClause()), relationRefs, scope))
	where = core.MergeInspectFields(where, i.tailClauseFields(tail, relationRefs, scope))
	where = i.resolver.ThroughVirtual(where, relationRefs, scope, allSubqueries)

	return &core.InspectStatement{
		Operation:  core.InspectOpSelect,
		Tables:     tables,
		Fields:     fields,
		Where:      where,
		Subqueries: subqueries,
		Outputs:    i.selectOutputs(spec, relationRefs, scope),
	}
}

// testedFields are the columns a clause names to choose, group or order rows
// rather than to return them, collected exactly as a WHERE's are. The listener
// does not descend into subqueries, which are collected in their own right.
func (i *Inspector) testedFields(tree antlr.ParseTree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if tree == nil {
		return nil
	}
	listener := &whereColumnListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		inspector:               i,
		relationRefs:            refs,
		scope:                   scope,
		seen:                    make(map[string]bool),
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, tree)
	return listener.fields
}

// fromCallArgs are the argument lists of the functions a FROM clause calls.
// `JSON_TABLE(t1.c2, ...)` reads c2 once per row and returns it expanded, so
// the argument is a read the statement is scoped by, and a subquery in it is a
// nested statement of its own. A derived table is inspected in its own right,
// so the walk stops at one rather than charging its names out here.
func fromCallArgs(tree antlr.Tree) []antlr.ParseTree {
	var args []antlr.ParseTree
	for _, call := range core.CollectOutside[mysql.ITableFunctionContext, mysql.ISubqueryContext](tree) {
		if expr := core.TreeOrNil(call.Expr()); expr != nil {
			args = append(args, expr)
		}
	}
	return args
}

// fromFields are the columns a FROM clause names without returning them,
// wherever the clause is: the FROM list of a select, or the relations a
// multi-table UPDATE or DELETE names. A join pairs rows on them, ON taking an
// expression, USING giving bare column names that belong to every relation
// carrying them and NATURAL naming nothing at all; a function called in the
// clause takes them as arguments.
func (i *Inspector) fromFields(tree antlr.ParseTree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if tree == nil {
		return nil
	}
	var fields []core.InspectField
	for _, args := range fromCallArgs(tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(args, refs, scope))
	}
	for _, join := range core.CollectNodes[mysql.IJoinedTableContext](tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(core.TreeOrNil(join.Expr()), refs, scope))
		if list := join.IdentifierListWithParentheses(); list != nil && list.IdentifierList() != nil {
			names := make([]string, 0, len(list.IdentifierList().AllIdentifier()))
			for _, identifier := range list.IdentifierList().AllIdentifier() {
				names = append(names, i.dialect.NormalizeIdentifier(identifier.GetText()))
			}
			fields = core.MergeInspectFields(fields, i.resolver.NamedColumns(names, refs, scope))
		}
		if join.NaturalJoinType() != nil {
			fields = core.MergeInspectFields(fields, i.resolver.SharedColumns(refs, scope))
		}
	}
	return fields
}

// branchClauseFields are the columns the clauses of one branch name without
// returning: GROUP BY, HAVING and a named window.
func (i *Inspector) branchClauseFields(spec mysql.IQuerySpecificationContext, refs []core.RelationRef, scope core.Scope, projection []core.InspectField) []core.InspectField {
	if spec == nil {
		return nil
	}
	var fields []core.InspectField
	for _, clause := range []antlr.ParseTree{
		core.TreeOrNil(spec.GroupByClause()),
		core.TreeOrNil(spec.HavingClause()),
		core.TreeOrNil(spec.WindowClause()),
	} {
		fields = core.MergeInspectFields(fields, i.testedFields(clause, refs, scope))
	}
	fields = core.MergeInspectFields(fields, i.overAndFilterFields(spec, refs, scope))
	return core.DistinctTestsProjection(isDistinct(spec), fields, projection)
}

// overAndFilterFields are the columns an OVER or a FILTER names where the
// clause is written inline on a result column rather than as a WINDOW clause
// of its own. Both order or choose the rows an aggregate counts, so what they
// name is tested even where the column itself is never returned. MySQL has no
// FILTER clause.
func (i *Inspector) overAndFilterFields(tree antlr.Tree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	var fields []core.InspectField
	for _, over := range core.CollectNodes[mysql.IWindowingClauseContext](tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(over, refs, scope))
	}
	return fields
}

// isDistinct reports whether a query specification carries SELECT DISTINCT.
// MySQL puts it among the select options rather than in a clause of its own.
func isDistinct(spec mysql.IQuerySpecificationContext) bool {
	for _, option := range spec.AllSelectOption() {
		if option == nil {
			continue
		}
		if specOption := option.QuerySpecOption(); specOption != nil && specOption.DISTINCT_SYMBOL() != nil {
			return true
		}
	}
	return false
}

// compoundOperators are the set operators whose plain form collapses duplicate
// rows.
var compoundOperators = []int{
	mysql.MySQLParserUNION_SYMBOL,
	mysql.MySQLParserINTERSECT_SYMBOL,
	mysql.MySQLParserEXCEPT_SYMBOL,
}

// tailClauseFields are the columns ORDER BY names. It sits after every branch
// of a compound select rather than inside one.
func (i *Inspector) tailClauseFields(qe mysql.IQueryExpressionContext, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if qe == nil {
		return nil
	}
	return i.testedFields(core.TreeOrNil(qe.OrderClause()), refs, scope)
}

// extractBranchClauseSubqueries collects the subqueries in the clauses of a
// branch that are neither the FROM list, the select list nor the WHERE. All
// three take an expression, and the server runs a subquery in each.
func (i *Inspector) extractBranchClauseSubqueries(spec mysql.IQuerySpecificationContext) []core.InspectStatement {
	if spec == nil {
		return nil
	}
	var subqueries []core.InspectStatement
	if group := spec.GroupByClause(); group != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(group)...)
	}
	if having := spec.HavingClause(); having != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(having)...)
	}
	// A window named here rather than written inline: the select-list walk
	// reaches OVER (...), not WINDOW w AS (...).
	if window := spec.WindowClause(); window != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(window)...)
	}
	return core.AsFilter(subqueries)
}

// inspectTableShorthand analyzes TABLE t1, which is SELECT * FROM t1.
func (i *Inspector) inspectTableShorthand(ref mysql.ITableRefContext) *core.InspectStatement {
	unknown := core.UnknownStatement()
	schema, table := i.resolveTableRef(ref)
	if table == "" {
		return &unknown
	}
	// The columns are the statement, as they are for the SELECT * it stands
	// for. Without them the see check has no field to find and hides nothing.
	fields := core.TableFields(i.meta, schema, table, i.dialect)
	outputs := make([]string, 0, len(fields))
	for _, field := range fields {
		outputs = append(outputs, core.OutputName(field))
	}
	return &core.InspectStatement{
		Operation: core.InspectOpSelect,
		Tables:    []core.InspectTable{{Name: table, Schema: schema}},
		Fields:    fields,
		Outputs:   outputs,
	}
}

// ============================================
// INSERT
// ============================================

func (i *Inspector) inspectInsert(stmt mysql.IInsertStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpInsert}

	schema, tableName := i.resolveTableRef(stmt.TableRef())
	if tableName == "" {
		return nil
	}
	result.Tables = []core.InspectTable{{Name: tableName, Schema: schema}}

	// Column list (from Fields).
	var explicitCols []string
	if fc := stmt.InsertFromConstructor(); fc != nil {
		if f := fc.Fields(); f != nil {
			explicitCols = i.collectInsertFields(f)
		}
	}
	if iqe := stmt.InsertQueryExpression(); iqe != nil {
		if f := iqe.Fields(); f != nil && len(explicitCols) == 0 {
			explicitCols = i.collectInsertFields(f)
		}
	}

	if len(explicitCols) > 0 {
		for _, name := range explicitCols {
			result.Fields = append(result.Fields, core.InspectField{
				Name:   name,
				Table:  tableName,
				Schema: schema,
			})
		}
	} else if ul := stmt.UpdateList(); ul != nil {
		// The SET form names the columns it writes on the left of each
		// assignment, and reads whatever the right of it names.
		result.Fields = i.updateListFields(ul, schema, tableName)
		i.chargeSetReads(result, ul, schema, tableName)
	} else {
		// No column list: expand to all columns from metadata.
		result.Fields = core.TableFields(i.meta, schema, tableName, i.dialect)
	}

	// INSERT ... SELECT: source SELECT becomes a subquery.
	if iqe := stmt.InsertQueryExpression(); iqe != nil {
		if qop := iqe.QueryExpressionOrParens(); qop != nil {
			if sub := i.inspectQueryExpressionOrParens(qop); core.CarriesRead(sub) {
				result.Subqueries = append(result.Subqueries, *sub)
			}
		}
	}
	// VALUES with embedded subqueries.
	if fc := stmt.InsertFromConstructor(); fc != nil {
		result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(fc)...)
	}
	// ON DUPLICATE KEY UPDATE: subqueries in RHS of SET expressions. The
	// clause also rewrites the row it conflicts with, so the row that was
	// there does not survive and insert alone is not the right it needs.
	if iul := stmt.InsertUpdateList(); iul != nil {
		i.chargeSetReads(result, iul.UpdateList(), schema, tableName)
		core.AlsoPerforms(result, core.InspectOpUpdate,
			i.updateListFields(iul.UpdateList(), schema, tableName))
	}

	return result
}

// inspectReplace handles REPLACE statements. REPLACE shares its grammar shape
// with INSERT, so it goes through the same field and subquery extraction. It
// deletes whatever row it conflicts with before inserting, which is a right of
// its own rather than part of the write.
func (i *Inspector) inspectReplace(stmt mysql.IReplaceStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpInsert}

	schema, tableName := i.resolveTableRef(stmt.TableRef())
	if tableName == "" {
		return nil
	}
	result.Tables = []core.InspectTable{{Name: tableName, Schema: schema}}

	var explicitCols []string
	if fc := stmt.InsertFromConstructor(); fc != nil {
		if f := fc.Fields(); f != nil {
			explicitCols = i.collectInsertFields(f)
		}
	}
	if iqe := stmt.InsertQueryExpression(); iqe != nil {
		if f := iqe.Fields(); f != nil && len(explicitCols) == 0 {
			explicitCols = i.collectInsertFields(f)
		}
	}

	if len(explicitCols) > 0 {
		for _, name := range explicitCols {
			result.Fields = append(result.Fields, core.InspectField{
				Name: name, Table: tableName, Schema: schema,
			})
		}
	} else if ul := stmt.UpdateList(); ul != nil {
		result.Fields = i.updateListFields(ul, schema, tableName)
		i.chargeSetReads(result, ul, schema, tableName)
	} else {
		result.Fields = core.TableFields(i.meta, schema, tableName, i.dialect)
	}

	if iqe := stmt.InsertQueryExpression(); iqe != nil {
		if qop := iqe.QueryExpressionOrParens(); qop != nil {
			if sub := i.inspectQueryExpressionOrParens(qop); core.CarriesRead(sub) {
				result.Subqueries = append(result.Subqueries, *sub)
			}
		}
	}
	if fc := stmt.InsertFromConstructor(); fc != nil {
		result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(fc)...)
	}
	core.AlsoPerforms(result, core.InspectOpDelete, nil)
	return result
}

// updateListFields are the columns a SET list writes.
func (i *Inspector) updateListFields(
	list mysql.IUpdateListContext,
	schema, table string,
) []core.InspectField {
	if list == nil {
		return nil
	}
	var fields []core.InspectField
	for _, el := range list.AllUpdateElement() {
		if name := i.columnRefName(el.ColumnRef()); name != "" {
			fields = append(fields, core.InspectField{Name: name, Table: table, Schema: schema})
		}
	}
	return fields
}

// chargeSetReads adds what the right of each assignment in a SET list reads:
// the columns whose values it stores, and the subqueries nested under it.
func (i *Inspector) chargeSetReads(
	result *core.InspectStatement,
	list mysql.IUpdateListContext,
	schema, table string,
) {
	result.Where = core.MergeInspectFields(result.Where, i.updateListReads(list, schema, table))
	result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(list)...)
}

// updateListReads are the columns the right of a SET list reads, whose values
// the assignment stores where masking cannot reach them.
func (i *Inspector) updateListReads(
	list mysql.IUpdateListContext,
	schema, table string,
) []core.InspectField {
	if list == nil {
		return nil
	}
	refs := []core.RelationRef{{Table: table, Schema: schema}}
	var fields []core.InspectField
	for _, el := range list.AllUpdateElement() {
		if expr := el.Expr(); expr != nil {
			fields = core.MergeInspectFields(fields, i.testedFields(expr, refs, core.Scope{}))
		}
	}
	return fields
}

// inspectExplainable reads the statement an EXPLAIN wraps. A form this does
// not list resolves to nothing, which the floor reports as unknown.
func (i *Inspector) inspectExplainable(stmt mysql.IExplainableStatementContext) *core.InspectStatement {
	if stmt == nil {
		return nil
	}
	switch {
	case stmt.SelectStatement() != nil:
		return i.inspectSelectStatement(stmt.SelectStatement())
	case stmt.InsertStatement() != nil:
		return i.inspectInsert(stmt.InsertStatement())
	case stmt.UpdateStatement() != nil:
		return i.inspectUpdate(stmt.UpdateStatement())
	case stmt.DeleteStatement() != nil:
		return i.inspectDelete(stmt.DeleteStatement())
	case stmt.ReplaceStatement() != nil:
		return i.inspectReplace(stmt.ReplaceStatement())
	}
	return nil
}

// collectInsertFields collects the column names listed in (col1, col2, ...).
func (i *Inspector) collectInsertFields(f mysql.IFieldsContext) []string {
	var names []string
	for _, ii := range f.AllInsertIdentifier() {
		if cr := ii.ColumnRef(); cr != nil {
			if name := i.columnRefName(cr); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

func (i *Inspector) inspectQueryExpressionOrParens(ctx mysql.IQueryExpressionOrParensContext) *core.InspectStatement {
	if ctx == nil {
		return nil
	}
	for _, child := range ctx.GetChildren() {
		switch c := child.(type) {
		case mysql.IQueryExpressionContext:
			return i.inspectQueryExpression(c)
		case mysql.IQueryExpressionParensContext:
			return i.inspectQueryExpressionParens(c)
		}
	}
	return nil
}

// ============================================
// UPDATE
// ============================================

func (i *Inspector) inspectUpdate(stmt mysql.IUpdateStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpUpdate}

	// A WITH clause on a DML statement is the read it is on a SELECT, and the
	// write does not cover the rows it reads.
	ctes, cteBodies := i.extractCTEsFromWithClause(stmt.WithClause())
	result.Subqueries = append(result.Subqueries, cteBodies...)

	relationRefs, subqueryColumns := i.extractRelationRefsFromTableRefList(stmt.TableReferenceList())
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns}
	fromSubqueries := i.extractFromSubqueries(core.TreeOrNil(stmt.TableReferenceList()))
	result.Subqueries = append(result.Subqueries, fromSubqueries...)

	result.Tables = i.resolver.Tables(relationRefs, scope)
	if len(result.Tables) == 0 {
		return nil
	}

	// First real table is the primary target. SET columns without table prefix attach to it.
	var targetSchema, targetTable string
	for _, ref := range relationRefs {
		if ref.Schema != "" {
			targetSchema = ref.Schema
			targetTable = ref.Table
			break
		}
	}

	var stored []core.InspectField
	if ul := stmt.UpdateList(); ul != nil {
		for _, el := range ul.AllUpdateElement() {
			colName := i.columnRefName(el.ColumnRef())
			if colName == "" {
				continue
			}
			schema, table := i.columnRefQualifierTable(el.ColumnRef(), relationRefs)
			if table == "" {
				table = targetTable
				schema = targetSchema
			}
			result.Fields = append(result.Fields, core.InspectField{
				Name:   colName,
				Table:  table,
				Schema: schema,
			})
			if expr := el.Expr(); expr != nil {
				stored = core.MergeInspectFields(stored, i.testedFields(expr, relationRefs, scope))
				result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(expr)...)
			}
		}
	}

	if wc := stmt.WhereClause(); wc != nil {
		if expr := wc.Expr(); expr != nil {
			where, subs := i.extractWhereFieldsFromExpr(expr, relationRefs, scope)
			result.Where = where
			result.Subqueries = append(result.Subqueries, subs...)
		}
	}
	result.Where = core.MergeInspectFields(result.Where,
		i.fromFields(core.TreeOrNil(stmt.TableReferenceList()), relationRefs, scope))
	// A column on the right of an assignment is read and its value stored, so
	// it belongs with what the statement reads without returning it.
	result.Where = core.MergeInspectFields(result.Where, stored)
	// MySQL lets a single-table write order and limit itself, and which row it
	// reaches is an answer about the column it orders by.
	result.Where = core.MergeInspectFields(result.Where,
		i.testedFields(core.TreeOrNil(stmt.OrderClause()), relationRefs, scope))

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	// A multi-table UPDATE writes the tables its SET list names and reads the
	// rest.
	core.SplitWrite(result)
	return result
}

// ============================================
// DELETE
// ============================================

func (i *Inspector) inspectDelete(stmt mysql.IDeleteStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpDelete}

	// A WITH clause on a DML statement is the read it is on a SELECT, and the
	// write does not cover the rows it reads.
	ctes, cteBodies := i.extractCTEsFromWithClause(stmt.WithClause())
	result.Subqueries = append(result.Subqueries, cteBodies...)

	// sourceRefs covers every relation in scope for column resolution and the
	// WHERE clause; targetRefs are the tables actually being deleted from.
	var sourceRefs []core.RelationRef
	var targetRefs []core.RelationRef

	// Multi-table form (DELETE FROM list ... or DELETE alias_list FROM list).
	var subqueryColumns map[string][]core.Column
	if list := stmt.TableReferenceList(); list != nil {
		refs, columns := i.extractRelationRefsFromTableRefList(list)
		sourceRefs, subqueryColumns = refs, columns
		// A derived table in the list is a read of its own, and nothing else
		// in a DELETE reaches the tables behind it.
		result.Subqueries = append(result.Subqueries, i.extractFromSubqueries(list)...)
	}

	// Single-table form: DELETE FROM tbl [alias].
	if tr := stmt.TableRef(); tr != nil && len(sourceRefs) == 0 {
		schema, table := i.resolveTableRef(tr)
		if table != "" {
			ref := core.RelationRef{Schema: schema, Table: table}
			if ta := stmt.TableAlias(); ta != nil {
				ref.Alias = i.dialect.NormalizeIdentifier(ta.Identifier().GetText())
			}
			sourceRefs = append(sourceRefs, ref)
		}
	}
	// DELETE FROM tbl USING list_of_tables, tbl is the only target; USING
	// list became sourceRefs above. Make sure tbl is in sourceRefs too.
	if tr := stmt.TableRef(); tr != nil && len(sourceRefs) > 0 && stmt.USING_SYMBOL() != nil {
		schema, table := i.resolveTableRef(tr)
		if table != "" {
			targetRefs = append(targetRefs, core.RelationRef{Schema: schema, Table: table})
		}
	}

	// DELETE alias_list FROM list, resolve each alias against sourceRefs.
	if ar := stmt.TableAliasRefList(); ar != nil {
		for _, tw := range ar.AllTableRefWithWildcard() {
			schema, name := i.resolveName(strings.TrimSuffix(tw.GetText(), ".*"))
			if name == "" {
				continue
			}
			resolved := i.resolveDeleteTarget(name, schema, sourceRefs)
			targetRefs = append(targetRefs, resolved)
		}
	}

	// If neither USING nor an alias list was present, every source ref is also
	// a target (single-table form, or `DELETE FROM list_of_tables` is illegal
	// in MySQL anyway).
	if len(targetRefs) == 0 {
		targetRefs = sourceRefs
	}

	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns}
	result.Tables = i.resolver.Tables(targetRefs, scope)
	if len(result.Tables) == 0 {
		return nil
	}

	if wc := stmt.WhereClause(); wc != nil {
		if expr := wc.Expr(); expr != nil {
			where, subs := i.extractWhereFieldsFromExpr(expr, sourceRefs, scope)
			result.Where = where
			result.Subqueries = append(result.Subqueries, subs...)
		}
	}
	result.Where = core.MergeInspectFields(result.Where,
		i.fromFields(core.TreeOrNil(stmt.TableReferenceList()), sourceRefs, scope))
	// MySQL lets a single-table delete order and limit itself, and which row
	// goes is an answer about the column it orders by.
	result.Where = core.MergeInspectFields(result.Where,
		i.testedFields(core.TreeOrNil(stmt.OrderClause()), sourceRefs, scope))

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	// The relations a multi-table DELETE joins against without deleting from
	// are read, and nothing else in the statement reaches them.
	core.AlsoReads(result, core.TablesExcept(i.resolver.Tables(sourceRefs, scope), result.Tables))
	return result
}

// resolveDeleteTarget maps a target name (which may be a table name or an
// alias) to the matching relation in sourceRefs. If no match is found we
// fall back to the literal name with an empty schema so the permission
// checker can deny the unknown table.
func (i *Inspector) resolveDeleteTarget(name, schema string, sourceRefs []core.RelationRef) core.RelationRef {
	norm := i.dialect.NormalizeIdentifier(name)
	for _, ref := range sourceRefs {
		key := ref.Alias
		if key == "" {
			key = ref.Table
		}
		if i.dialect.NormalizeIdentifier(key) == norm {
			return ref
		}
	}
	return core.RelationRef{Schema: schema, Table: norm}
}

// ============================================
// TRUNCATE / DROP / ALTER / CREATE
// ============================================

func (i *Inspector) inspectTruncate(stmt mysql.ITruncateTableStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpTruncate}
	schema, table := i.resolveTableRef(stmt.TableRef())
	if table != "" {
		result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
	}
	return result
}

func (i *Inspector) inspectDrop(stmt mysql.IDropStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpDrop}
	if dt := stmt.DropTable(); dt != nil {
		if list := dt.TableRefList(); list != nil {
			for _, tr := range list.AllTableRef() {
				schema, table := i.resolveTableRef(tr)
				if table != "" {
					result.Tables = append(result.Tables, core.InspectTable{Name: table, Schema: schema})
				}
			}
		}
	}
	return result
}

func (i *Inspector) inspectAlter(stmt mysql.IAlterStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpAlter}
	if at := stmt.AlterTable(); at != nil {
		schema, table := i.resolveTableRef(at.TableRef())
		if table != "" {
			result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
		}
	}
	// Replacing a view body is the same read CREATE VIEW performs, and anyone
	// selecting the view inherits it.
	if av := stmt.AlterView(); av != nil {
		result.Subqueries = i.viewBody(av.ViewTail())
	}
	return result
}

func (i *Inspector) inspectCreate(stmt mysql.ICreateStatementContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpCreate}
	if ct := stmt.CreateTable(); ct != nil {
		if tn := ct.TableName(); tn != nil {
			schema, table := i.resolveTableName(tn)
			if table != "" {
				result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
			}
		}
		if as := ct.DuplicateAsQueryExpression(); as != nil {
			result.Subqueries = i.sourceQuery(as.QueryExpressionOrParens())
		}
	}
	if cv := stmt.CreateView(); cv != nil {
		if vn := cv.ViewName(); vn != nil {
			schema, view := i.resolveViewName(vn)
			if view != "" {
				result.Tables = []core.InspectTable{{Name: view, Schema: schema}}
			}
		}
		result.Subqueries = i.viewBody(cv.ViewTail())
	}
	// A routine, a trigger and an event body carry plain statements as parse
	// nodes. Creating one is administration, and each statement in the body
	// still needs the rights for the rows it names, whenever it runs.
	for _, body := range []antlr.ParseTree{
		core.TreeOrNil(stmt.CreateProcedure()),
		core.TreeOrNil(stmt.CreateFunction()),
		core.TreeOrNil(stmt.CreateTrigger()),
		core.TreeOrNil(stmt.CreateEvent()),
	} {
		if body != nil {
			result.Subqueries = append(result.Subqueries, i.bodyStatements(body)...)
		}
	}
	return result
}

// bodyStatements is what the statements carried inside node require, together
// with the queries it reads outside any of them. Only the outermost of either
// is inspected: one nested deeper is part of a statement already read, which
// reports it itself. SQLite has the same function over the four statement
// kinds its trigger bodies hold.
func (i *Inspector) bodyStatements(node antlr.ParseTree) []core.InspectStatement {
	listener := &bodyStatementListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		inspector:               i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, node)
	return listener.results
}

type bodyStatementListener struct {
	*mysql.BaseMySQLParserListener
	inspector *Inspector
	results   []core.InspectStatement
	depth     int
}

func (l *bodyStatementListener) collect(read *core.InspectStatement) {
	if l.depth == 0 {
		l.results = append(l.results, core.OrUnknown(read))
	}
	l.depth++
}

func (l *bodyStatementListener) EnterSimpleStatement(ctx *mysql.SimpleStatementContext) {
	l.collect(l.inspector.inspectStatement(ctx))
}

func (l *bodyStatementListener) ExitSimpleStatement(_ *mysql.SimpleStatementContext) { l.depth-- }

// A body also reads where its grammar carries a query rather than a statement,
// a RETURN and a cursor declaration among them. queryExpression is the node
// every one of those reaches, so the carriers do not have to be enumerated.
func (l *bodyStatementListener) EnterQueryExpression(ctx *mysql.QueryExpressionContext) {
	l.collect(l.inspector.inspectQueryExpression(ctx))
}

func (l *bodyStatementListener) ExitQueryExpression(_ *mysql.QueryExpressionContext) { l.depth-- }

// loadTarget is the insert a LOAD DATA performs. A file with no column list
// fills every column, which is what naming none asks the right on.
func (i *Inspector) loadTarget(stmt mysql.ILoadStatementContext) core.InspectStatement {
	schema, table := i.resolveTableRef(stmt.TableRef())
	if table == "" {
		return core.UnknownStatement()
	}
	read := core.InspectStatement{
		Operation: core.InspectOpInsert,
		Tables:    []core.InspectTable{{Name: table, Schema: schema}},
	}
	tail := stmt.LoadDataFileTail()
	if tail == nil {
		return read
	}
	set := tail.UpdateList()
	i.chargeSetReads(&read, set, schema, table)
	var columns mysql.IFieldOrVariableListContext
	if targets := tail.LoadDataFileTargetList(); targets != nil {
		columns = targets.FieldOrVariableList()
	}
	if columns == nil {
		// The file fills every column, which naming none asks the right on, so
		// a column the SET list also fills is already covered.
		return read
	}
	for _, col := range columns.AllColumnRef() {
		if name := i.columnRefName(col); name != "" {
			read.Fields = append(read.Fields, core.InspectField{Name: name, Table: table, Schema: schema})
		}
	}
	read.Fields = core.MergeInspectFields(read.Fields, i.updateListFields(set, schema, table))
	return read
}

// inspectHandler reads HANDLER, which walks a table's rows past the optimizer:
// manage for that, and select on the rows it opens or returns.
func (i *Inspector) inspectHandler(stmt mysql.IHandlerStatementContext) *core.InspectStatement {
	if stmt.OPEN_SYMBOL() != nil {
		schema, table := i.resolveTableRef(stmt.TableRef())
		read := core.NestUnderUnknown(core.InspectStatement{
			Operation: core.InspectOpSelect,
			Tables:    []core.InspectTable{{Name: table, Schema: schema}},
		})
		return &read
	}
	if stmt.READ_SYMBOL() == nil {
		unknown := core.UnknownStatement()
		return &unknown
	}
	// READ names the handler, which is the table's name unless the OPEN gave
	// an alias. A name the catalog does not hold may stand for any table.
	var fields []core.InspectField
	schema, table := "", ""
	if id := stmt.Identifier(); id != nil {
		schema, table = i.resolveName(id.GetText())
		fields = core.TableFields(i.meta, schema, table, i.dialect)
	}
	if len(fields) == 0 {
		unreadable := core.UnreadableStatement()
		return &unreadable
	}
	row := core.InspectStatement{
		Operation: core.InspectOpSelect,
		Tables:    []core.InspectTable{{Name: table, Schema: schema}},
		Fields:    fields,
	}
	if wc := stmt.WhereClause(); wc != nil {
		refs := []core.RelationRef{{Schema: schema, Table: table}}
		row.Where, row.Subqueries = i.extractWhereFieldsFromExpr(wc.Expr(), refs, core.Scope{})
	}
	read := core.NestUnderUnknown(row)
	return &read
}

// viewBody is the query a view is defined as, shared by CREATE VIEW and the
// ALTER VIEW that replaces it.
func (i *Inspector) viewBody(tail mysql.IViewTailContext) []core.InspectStatement {
	if tail == nil || tail.ViewSelect() == nil {
		return nil
	}
	return i.sourceQuery(tail.ViewSelect().QueryExpressionOrParens())
}

// preparedBody is the statement a PREPARE names, read out of the text literal
// carrying it, which is SQL of this dialect.
func (i *Inspector) preparedBody(stmt mysql.IPreparedStatementContext) []core.InspectStatement {
	// EXECUTE and DEALLOCATE name a handle bound in the session, and a body
	// arriving through a user variable is session state too. Neither is
	// statically visible, so the caller is left with the floor alone.
	lit := stmt.TextLiteral()
	// A body carried inside a body is not read again, which MySQL refuses too.
	if lit == nil || i.resolver.InBody {
		return nil
	}
	body := NewInspector(i.dialect, i.meta)
	body.resolver.InBody = true
	return body.Inspect(textLiteralValue(lit))
}

// textLiteralValue is the string a text literal stands for. MySQL writes one as
// adjacent quoted parts that concatenate, and hides a quote inside a part by
// doubling it or by a backslash.
func textLiteralValue(lit mysql.ITextLiteralContext) string {
	var value strings.Builder
	for _, part := range lit.AllTextStringLiteral() {
		raw := part.GetText()
		if len(raw) < 2 {
			continue
		}
		quote := raw[0]
		value.WriteString(unescapeText(raw[1:len(raw)-1], quote))
	}
	return value.String()
}

// textEscapes are the backslash sequences that do not stand for the character
// they precede. Leaving \n as an n would run two SQL tokens together.
var textEscapes = map[byte]byte{'0': 0, 'b': '\b', 'n': '\n', 'r': '\r', 't': '\t', 'Z': 26}

func unescapeText(body string, quote byte) string {
	var out strings.Builder
	out.Grow(len(body))
	for idx := 0; idx < len(body); idx++ {
		switch {
		case body[idx] == quote && idx+1 < len(body) && body[idx+1] == quote:
			idx++
		case body[idx] == '\\' && idx+1 < len(body):
			idx++
			if escaped, ok := textEscapes[body[idx]]; ok {
				out.WriteByte(escaped)
				continue
			}
		}
		out.WriteByte(body[idx])
	}
	return out.String()
}

// sourceQuery is the query a CREATE TABLE ... AS or a CREATE VIEW is filled from, as its own
// statement: creating it needs manage, reading it still needs select.
func (i *Inspector) sourceQuery(source mysql.IQueryExpressionOrParensContext) []core.InspectStatement {
	if source == nil {
		return nil
	}
	return []core.InspectStatement{core.OrUnknown(i.inspectQueryExpressionOrParens(source))}
}

// ============================================
// HELPERS: name resolution
// ============================================

// resolveTableRef extracts (schema, table) from a TableRef. A bare name
// resolves through the resolver, so a write target and a FROM relation cannot
// answer differently for one name.
func (i *Inspector) resolveTableRef(tr mysql.ITableRefContext) (schema, table string) {
	if tr == nil {
		return "", ""
	}
	return i.resolveName(tr.GetText())
}

// resolveViewName mirrors resolveTableRef for ViewName nodes.
func (i *Inspector) resolveViewName(vn mysql.IViewNameContext) (schema, view string) {
	if vn == nil {
		return "", ""
	}
	return i.resolveName(vn.GetText())
}

// resolveTableName mirrors resolveTableRef for TableName nodes (used by CREATE TABLE).
func (i *Inspector) resolveTableName(tn mysql.ITableNameContext) (schema, table string) {
	if tn == nil {
		return "", ""
	}
	return i.resolveName(tn.GetText())
}

func (i *Inspector) resolveName(raw string) (schema, table string) {
	schema, table, qualified := splitQualifiedNameParts(i.dialect, raw, core.GetDefaultSchema(i.meta))
	if qualified || table == "" {
		return schema, table
	}
	return i.resolver.SchemaFor(schema, table), table
}

// splitQualifiedNameParts also reports whether raw carried the schema. The
// caller cannot tell from schema alone, which holds the default for a bare name.
func splitQualifiedNameParts(d *Dialect, raw, defaultSchema string) (schema, table string, qualified bool) {
	parts := splitDotted(raw)
	switch len(parts) {
	case 0:
		return "", "", false
	case 1:
		return defaultSchema, d.NormalizeIdentifier(parts[0]), false
	default:
		return d.NormalizeIdentifier(parts[0]), d.NormalizeIdentifier(parts[len(parts)-1]), true
	}
}

// splitDotted splits "a.b" while honouring backtick-quoted segments containing dots.
func splitDotted(s string) []string {
	var parts []string
	var buf strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '`' {
			buf.WriteByte(c)
			inQuote = !inQuote
			continue
		}
		if c == '.' && !inQuote {
			parts = append(parts, buf.String())
			buf.Reset()
			continue
		}
		buf.WriteByte(c)
	}
	if buf.Len() > 0 {
		parts = append(parts, buf.String())
	}
	return parts
}

// columnRefName returns the unqualified column name from a ColumnRef.
func (i *Inspector) columnRefName(cr mysql.IColumnRefContext) string {
	if cr == nil {
		return ""
	}
	fi := cr.FieldIdentifier()
	if fi == nil {
		return ""
	}
	// FieldIdentifier is either a QualifiedIdentifier or a DotIdentifier.
	if qi := fi.QualifiedIdentifier(); qi != nil {
		parts := splitDotted(qi.GetText())
		if di := fi.DotIdentifier(); di != nil {
			// schema.table.column form: QualifiedIdentifier holds schema.table,
			// DotIdentifier holds .column.
			parts = append(parts, strings.TrimPrefix(di.GetText(), "."))
		}
		if len(parts) == 0 {
			return ""
		}
		return i.dialect.NormalizeIdentifier(parts[len(parts)-1])
	}
	if di := fi.DotIdentifier(); di != nil {
		return i.dialect.NormalizeIdentifier(strings.TrimPrefix(di.GetText(), "."))
	}
	return ""
}

// columnRefQualifierTable returns (schema, table) for a qualified column ref
// like "t.c" or "s.t.c". Empty strings when unqualified.
func (i *Inspector) columnRefQualifierTable(cr mysql.IColumnRefContext, refs []core.RelationRef) (schema, table string) {
	if cr == nil {
		return "", ""
	}
	fi := cr.FieldIdentifier()
	if fi == nil {
		return "", ""
	}
	var parts []string
	if qi := fi.QualifiedIdentifier(); qi != nil {
		parts = splitDotted(qi.GetText())
		if di := fi.DotIdentifier(); di != nil {
			parts = append(parts, strings.TrimPrefix(di.GetText(), "."))
		}
	} else if di := fi.DotIdentifier(); di != nil {
		parts = []string{strings.TrimPrefix(di.GetText(), ".")}
	}
	if len(parts) < 2 {
		return "", ""
	}
	// schema.table.col
	if len(parts) == 3 {
		return i.dialect.NormalizeIdentifier(parts[0]), i.dialect.NormalizeIdentifier(parts[1])
	}
	// table.col, resolve to a known relation.
	prefix := i.dialect.NormalizeIdentifier(parts[0])
	for _, r := range refs {
		key := r.Alias
		if key == "" {
			key = r.Table
		}
		if i.dialect.NormalizeIdentifier(key) == prefix {
			return r.Schema, r.Table
		}
	}
	return "", prefix
}

// ============================================
// RELATION REF EXTRACTION (FROM clause)
// ============================================

// extractRelationRefs walks a QuerySpecification's FROM clause and returns the
// physical refs plus a map of subquery-alias -> inferred columns.
func (i *Inspector) extractRelationRefs(spec mysql.IQuerySpecificationContext) ([]core.RelationRef, map[string][]core.Column) {
	fc := spec.FromClause()
	if fc == nil {
		return nil, nil
	}
	list := fc.TableReferenceList()
	if list == nil {
		return nil, nil
	}
	return i.extractRelationRefsFromTableRefList(list)
}

func (i *Inspector) extractRelationRefsFromTableRefList(list mysql.ITableReferenceListContext) ([]core.RelationRef, map[string][]core.Column) {
	// Error recovery leaves no list at all, and walking a nil tree panics,
	// which fails the request rather than refusing the statement.
	if list == nil {
		return nil, nil
	}
	effectiveSchema := i.meta.CurrentSchema
	if effectiveSchema == "" {
		effectiveSchema = i.meta.DefaultSchema
	}
	listener := &relationRefListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		dialect:                 i.dialect,
		meta:                    i.meta,
		defaultSchema:           effectiveSchema,
		inspector:               i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, list)

	subqueryColumns := make(map[string][]core.Column)
	for _, vt := range listener.vtabs {
		if len(vt.Columns) > 0 {
			subqueryColumns[vt.Table] = vt.Columns
		}
	}
	return listener.refs, subqueryColumns
}

// relationRefListener collects physical and derived (subquery-alias) refs
// from a TableReferenceList subtree.
type relationRefListener struct {
	*mysql.BaseMySQLParserListener
	dialect       *Dialect
	meta          core.Metadata
	defaultSchema string
	inspector     *Inspector

	refs           []core.RelationRef
	vtabs          []core.RelationRef
	subqueryDepth  int
	derivedCounter int
}

// Don't descend into FROM subqueries; their tables belong to their own scope.
func (l *relationRefListener) EnterSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth++
}
func (l *relationRefListener) ExitSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth--
}

func (l *relationRefListener) EnterSingleTable(ctx *mysql.SingleTableContext) {
	if l.subqueryDepth > 0 {
		return
	}
	tr := ctx.TableRef()
	if tr == nil {
		return
	}
	schema, table, qualified := splitQualifiedNameParts(l.dialect, tr.GetText(), l.defaultSchema)
	if table == "" {
		return
	}
	ref := core.RelationRef{
		Schema:        schema,
		Table:         table,
		Qualified:     qualified,
		ScopeStartPos: -1,
		ScopeEndPos:   -1,
	}
	if ta := ctx.TableAlias(); ta != nil {
		ref.Alias = l.dialect.NormalizeIdentifier(ta.Identifier().GetText())
	}
	if tok := tr.GetStart(); tok != nil {
		ref.Line = tok.GetLine()
		ref.Col = tok.GetColumn()
		ref.EndCol = tok.GetColumn() + len(tr.GetText())
	}
	l.refs = append(l.refs, ref)
}

func (l *relationRefListener) EnterDerivedTable(ctx *mysql.DerivedTableContext) {
	if l.subqueryDepth > 0 {
		return
	}

	alias := ""
	if ta := ctx.TableAlias(); ta != nil {
		alias = l.dialect.NormalizeIdentifier(ta.Identifier().GetText())
	}
	if alias == "" {
		l.derivedCounter++
		alias = "_subquery_" + string(rune('a'+l.derivedCounter-1))
	}

	// Infer columns from the subquery body.
	var cols []core.Column
	if cir := ctx.ColumnInternalRefList(); cir != nil {
		// Explicit column list: each ColumnInternalRef carries an Identifier.
		for _, child := range cir.GetChildren() {
			if c, ok := child.(mysql.IColumnInternalRefContext); ok {
				cols = append(cols, core.Column{
					Name: l.dialect.NormalizeIdentifier(c.Identifier().GetText()),
					Type: "unknown",
				})
			}
		}
	} else if sq := ctx.Subquery(); sq != nil {
		// A derived table hands up the names its select outputs, not the
		// columns its body reads.
		if sub := l.inspector.inspectSubquery(sq); sub != nil {
			names := sub.Outputs
			if names == nil {
				for _, f := range sub.Fields {
					names = append(names, core.OutputName(f))
				}
			}
			for _, name := range names {
				cols = append(cols, core.Column{Name: name, Type: "unknown"})
			}
		}
	}

	l.vtabs = append(l.vtabs, core.RelationRef{
		Table:     alias,
		Columns:   cols,
		IsVirtual: true,
	})
	l.refs = append(l.refs, core.RelationRef{
		Table:         alias,
		IsVirtual:     true,
		ScopeStartPos: -1,
		ScopeEndPos:   -1,
	})
}

// inspectSubquery inspects a MySQL Subquery node and returns its inspect
// statement (so callers can read out Fields).
func (i *Inspector) inspectSubquery(sq mysql.ISubqueryContext) *core.InspectStatement {
	if sq == nil {
		return nil
	}
	if qep := sq.QueryExpressionParens(); qep != nil {
		return i.inspectQueryExpressionParens(qep)
	}
	return nil
}

// ============================================
// SELECT FIELDS
// ============================================

func (i *Inspector) extractSelectFieldsWithResolution(
	spec mysql.IQuerySpecificationContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	subqueries []core.InspectStatement,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	fields := i.extractSelectFields(spec, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	return i.resolver.ThroughVirtual(fields, relationRefs, scope, subqueries)
}

func (i *Inspector) extractSelectFields(
	spec mysql.IQuerySpecificationContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}

	// MySQL's QuerySpecification has either "SELECT *" (with MULT_OPERATOR on
	// the SelectItemList) or a list of SelectItems.
	il := spec.SelectItemList()
	if il == nil {
		return nil
	}
	if il.MULT_OPERATOR() != nil && len(il.AllSelectItem()) == 0 {
		return i.resolver.Star(relationRefs, scope)
	}

	var fields []core.InspectField
	// Account for the leading "*, col1, col2" case: SELECT *, c1, c2.
	if il.MULT_OPERATOR() != nil {
		fields = append(fields, i.resolver.Star(relationRefs, scope)...)
	}
	for _, item := range il.AllSelectItem() {
		fields = append(fields, i.processSelectItem(item, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)...)
	}
	return fields
}

// soleColumnRef returns the column reference an expression is when no operator
// or call wraps it: "c1" or "t.c1", but not "c1 + 1" or "max(c1)".
func soleColumnRef(expr mysql.IExprContext) mysql.IColumnRefContext {
	if expr == nil {
		return nil
	}
	text := expr.GetText()
	var found mysql.IColumnRefContext
	var walk func(antlr.Tree)
	walk = func(node antlr.Tree) {
		if node == nil || found != nil {
			return
		}
		if cref, ok := node.(*mysql.ColumnRefContext); ok {
			found = cref
			return
		}
		for _, child := range node.GetChildren() {
			if ct, ok := child.(antlr.Tree); ok {
				walk(ct)
			}
		}
	}
	walk(expr)
	if found == nil || found.GetText() != text {
		return nil
	}
	return found
}

// selectOutputs are the names a select's item list hands up: a select alias
// where it has one, the column a bare reference names, or the columns a wild
// card expands to. A computed expression with no alias contributes nothing,
// since the name MySQL gives it is no column a join can pair on.
func (i *Inspector) selectOutputs(
	spec mysql.IQuerySpecificationContext,
	refs []core.RelationRef,
	scope core.Scope,
) []string {
	if spec == nil || spec.SelectItemList() == nil {
		return nil
	}
	il := spec.SelectItemList()
	var outputs []string
	if il.MULT_OPERATOR() != nil {
		for _, field := range i.resolver.Star(refs, scope) {
			outputs = append(outputs, core.OutputName(field))
		}
	}
	for _, item := range il.AllSelectItem() {
		if item == nil {
			continue
		}
		if tw := item.TableWild(); tw != nil {
			ids := tw.AllIdentifier()
			if len(ids) == 0 {
				continue
			}
			prefix := i.dialect.NormalizeIdentifier(ids[len(ids)-1].GetText())
			for _, field := range i.resolver.QualifiedStar(prefix, refs, scope) {
				outputs = append(outputs, core.OutputName(field))
			}
			continue
		}
		if alias := item.SelectAlias(); alias != nil {
			if name := i.aliasName(alias); name != "" {
				outputs = append(outputs, name)
				continue
			}
		}
		if expr := item.Expr(); expr != nil {
			if cref := soleColumnRef(expr); cref != nil {
				if name := i.dialect.NormalizeIdentifier(i.columnRefName(cref)); name != "" {
					outputs = append(outputs, name)
				}
			}
		}
	}
	return outputs
}

func (i *Inspector) processSelectItem(
	item mysql.ISelectItemContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	if item == nil {
		return nil
	}
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	// table.*
	if tw := item.TableWild(); tw != nil {
		ids := tw.AllIdentifier()
		if len(ids) == 0 {
			return nil
		}
		prefix := i.dialect.NormalizeIdentifier(ids[len(ids)-1].GetText())
		return i.resolver.QualifiedStar(prefix, relationRefs, scope)
	}
	// Expression (column ref or computed).
	expr := item.Expr()
	if expr == nil {
		return nil
	}
	exprFields := i.extractFieldsFromExpr(expr, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)
	if len(exprFields) == 1 {
		if alias := item.SelectAlias(); alias != nil {
			normalized := i.aliasName(alias)
			if normalized != "" {
				exprFields[0].Alias = &normalized
			}
		}
	}
	return exprFields
}

func (i *Inspector) aliasName(sa mysql.ISelectAliasContext) string {
	if sa == nil {
		return ""
	}
	if id := sa.Identifier(); id != nil {
		return i.dialect.NormalizeIdentifier(id.GetText())
	}
	if ts := sa.TextStringLiteral(); ts != nil {
		text := ts.GetText()
		text = strings.Trim(text, "'\"")
		return i.dialect.NormalizeIdentifier(text)
	}
	return ""
}

// ============================================
// EXPRESSION FIELD EXTRACTION
// ============================================

type exprColumnRef struct {
	name        string
	tablePrefix string
	schema      string
	line        int
	col         int
	endCol      int
}

func (i *Inspector) extractFieldsFromExpr(
	expr antlr.ParseTree,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	if expr == nil {
		return nil
	}
	listener := &exprColumnListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		inspector:               i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, expr)

	var fields []core.InspectField
	for _, ref := range listener.columns {
		field := i.resolveColumn(ref, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)
		if field != nil {
			field.StartLine = ref.line
			field.StartCol = ref.col
			field.EndCol = ref.endCol
			fields = append(fields, *field)
		}
	}
	return fields
}

type exprColumnListener struct {
	*mysql.BaseMySQLParserListener
	inspector     *Inspector
	columns       []exprColumnRef
	subqueryDepth int
}

func (l *exprColumnListener) EnterSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth++
}
func (l *exprColumnListener) ExitSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth--
}

func (l *exprColumnListener) EnterColumnRef(ctx *mysql.ColumnRefContext) {
	if l.subqueryDepth > 0 || ctx == nil {
		return
	}
	cr := l.inspector.columnRefParts(ctx)
	if cr.name == "" {
		return
	}
	l.columns = append(l.columns, cr)
}

// columnRefParts decomposes a ColumnRef into name, tablePrefix, schema, and
// source position.
func (i *Inspector) columnRefParts(ctx mysql.IColumnRefContext) exprColumnRef {
	var ref exprColumnRef
	fi := ctx.FieldIdentifier()
	if fi == nil {
		return ref
	}
	var parts []string
	if qi := fi.QualifiedIdentifier(); qi != nil {
		parts = splitDotted(qi.GetText())
		if di := fi.DotIdentifier(); di != nil {
			parts = append(parts, strings.TrimPrefix(di.GetText(), "."))
		}
	} else if di := fi.DotIdentifier(); di != nil {
		parts = []string{strings.TrimPrefix(di.GetText(), ".")}
	}
	if len(parts) == 0 {
		return ref
	}
	ref.name = i.dialect.NormalizeIdentifier(parts[len(parts)-1])
	if len(parts) >= 2 {
		ref.tablePrefix = i.dialect.NormalizeIdentifier(parts[len(parts)-2])
	}
	if len(parts) >= 3 {
		ref.schema = i.dialect.NormalizeIdentifier(parts[len(parts)-3])
	}
	if tok := ctx.GetStart(); tok != nil {
		ref.line = tok.GetLine()
		ref.col = tok.GetColumn()
		ref.endCol = tok.GetColumn() + len(ctx.GetText())
	}
	return ref
}

// resolveColumn maps a column reference to its source table using the relation
// refs in scope. Falls back to a single known table when ambiguous columns
// can't be resolved via metadata.
func (i *Inspector) resolveColumn(
	col exprColumnRef,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) *core.InspectField {
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	return i.resolver.SelectColumn(col.name, col.tablePrefix, nil, relationRefs, scope)
}

// ============================================
// WHERE
// ============================================

func (i *Inspector) extractWhereFields(spec mysql.IQuerySpecificationContext, refs []core.RelationRef, scope core.Scope) ([]core.InspectField, []core.InspectStatement) {
	wc := spec.WhereClause()
	if wc == nil {
		return nil, nil
	}
	return i.extractWhereFieldsFromExpr(wc.Expr(), refs, scope)
}

func (i *Inspector) extractWhereFieldsFromExpr(expr mysql.IExprContext, refs []core.RelationRef, scope core.Scope) ([]core.InspectField, []core.InspectStatement) {
	if expr == nil {
		return nil, nil
	}
	return i.testedFields(expr, refs, scope), core.AsFilter(i.extractEmbeddedSubqueries(expr))
}

type whereColumnListener struct {
	*mysql.BaseMySQLParserListener
	inspector    *Inspector
	relationRefs []core.RelationRef
	// scope is what the statement declared, so a name a CTE or a derived
	// table returns resolves to the column behind it.
	scope         core.Scope
	fields        []core.InspectField
	seen          map[string]bool
	subqueryDepth int
	// valuesDepth counts the VALUES(col) calls being walked. Inside one, the
	// name is the value the INSERT proposed for that column rather than the
	// one the row holds, so nothing is read there.
	valuesDepth int
}

func (l *whereColumnListener) EnterSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth++
}
func (l *whereColumnListener) ExitSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth--
}

func (l *whereColumnListener) EnterRuntimeFunctionCall(ctx *mysql.RuntimeFunctionCallContext) {
	if ctx.VALUES_SYMBOL() != nil {
		l.valuesDepth++
	}
}

func (l *whereColumnListener) ExitRuntimeFunctionCall(ctx *mysql.RuntimeFunctionCallContext) {
	if ctx.VALUES_SYMBOL() != nil {
		l.valuesDepth--
	}
}

func (l *whereColumnListener) EnterColumnRef(ctx *mysql.ColumnRefContext) {
	if l.subqueryDepth > 0 || l.valuesDepth > 0 || ctx == nil {
		return
	}
	cr := l.inspector.columnRefParts(ctx)
	if cr.name == "" {
		return
	}
	var resolved *core.InspectField
	if cr.tablePrefix != "" {
		resolved = l.inspector.resolver.Column(cr.tablePrefix, cr.name, l.relationRefs)
	} else {
		resolved = l.inspector.resolver.UnqualifiedColumn(cr.name, l.relationRefs, l.scope)
	}
	if resolved == nil {
		return
	}
	key := resolved.Schema + "." + resolved.Table + "." + resolved.Name
	if l.seen[key] {
		return
	}
	l.seen[key] = true
	l.fields = append(l.fields, *resolved)
}

// ============================================
// EMBEDDED SUBQUERIES
// ============================================

func (i *Inspector) extractEmbeddedSubqueries(node antlr.ParseTree) []core.InspectStatement {
	if node == nil {
		return nil
	}
	listener := &embeddedSubqueryListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		inspector:               i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, node)
	return listener.results
}

type embeddedSubqueryListener struct {
	*mysql.BaseMySQLParserListener
	inspector     *Inspector
	results       []core.InspectStatement
	subqueryDepth int
}

func (l *embeddedSubqueryListener) EnterSubquery(ctx *mysql.SubqueryContext) {
	if l.subqueryDepth == 0 && ctx != nil {
		if sub := l.inspector.inspectSubquery(ctx); core.CarriesRead(sub) {
			l.results = append(l.results, *sub)
		}
	}
	l.subqueryDepth++
}
func (l *embeddedSubqueryListener) ExitSubquery(_ *mysql.SubqueryContext) {
	l.subqueryDepth--
}

// extractSelectListSubqueries collects subqueries appearing in the SELECT
// projection (scalar subqueries).
func (i *Inspector) extractSelectListSubqueries(spec mysql.IQuerySpecificationContext) []core.InspectStatement {
	il := spec.SelectItemList()
	if il == nil {
		return nil
	}
	var out []core.InspectStatement
	for _, item := range il.AllSelectItem() {
		if expr := item.Expr(); expr != nil {
			out = append(out, i.extractEmbeddedSubqueries(expr)...)
		}
	}
	return out
}

// extractFromSubqueries collects InspectStatements for the derived tables in a
// FROM clause or in the table reference list an UPDATE or a DELETE reads.
func (i *Inspector) extractFromSubqueries(tree antlr.Tree) []core.InspectStatement {
	if tree == nil {
		return nil
	}
	listener := &fromSubqueryListener{
		BaseMySQLParserListener: &mysql.BaseMySQLParserListener{},
		inspector:               i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, tree)

	subqueries := listener.results
	for _, args := range fromCallArgs(tree) {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(args)...)
	}
	return subqueries
}

type fromSubqueryListener struct {
	*mysql.BaseMySQLParserListener
	inspector *Inspector
	results   []core.InspectStatement
	depth     int
}

// EnterSubquery, only direct subqueries at depth 0 count; nested are
// handled inside their parent.
func (l *fromSubqueryListener) EnterSubquery(ctx *mysql.SubqueryContext) {
	if l.depth == 0 && ctx != nil {
		// Walk up to confirm we're inside a DerivedTable (FROM subquery), not
		// an expression-level subquery (those are picked up by extractSelectListSubqueries
		// and extractWhereFields).
		if isDerivedTableSubquery(ctx) {
			if sub := l.inspector.inspectSubquery(ctx); core.CarriesRead(sub) {
				l.results = append(l.results, *sub)
			}
		}
	}
	l.depth++
}
func (l *fromSubqueryListener) ExitSubquery(_ *mysql.SubqueryContext) {
	l.depth--
}

func isDerivedTableSubquery(ctx *mysql.SubqueryContext) bool {
	parent := ctx.GetParent()
	for parent != nil {
		if _, ok := parent.(*mysql.DerivedTableContext); ok {
			return true
		}
		parent = parent.GetParent()
	}
	return false
}

// ============================================
// CTEs
// ============================================

func (i *Inspector) extractCTEsFromWithClause(w mysql.IWithClauseContext) ([]core.RelationRef, []core.InspectStatement) {
	if w == nil {
		return nil, nil
	}
	var ctes []core.RelationRef
	var subs []core.InspectStatement

	// Names before bodies: a body cannot be walked until the clause it may refer
	// to is known.
	elements := w.AllCommonTableExpression()
	names := make([]string, 0, len(elements))
	for _, cte := range elements {
		name := ""
		if cte != nil {
			if id := cte.Identifier(); id != nil {
				name = i.dialect.NormalizeIdentifier(id.GetText())
			}
		}
		names = append(names, name)
	}
	recursive := w.RECURSIVE_SYMBOL() != nil

	for idx, cte := range elements {
		if cte == nil {
			continue
		}
		name := names[idx]
		var cols []core.Column
		if sq := cte.Subquery(); sq != nil {
			if sub := i.inspectSubquery(sq); sub != nil {
				subs = append(subs, *sub)
				i.resolver.DropVirtual(subs[len(subs)-1:], core.CTEScope(names, idx, recursive))
				for _, f := range subs[len(subs)-1].Fields {
					cols = append(cols, core.Column{Name: f.Name, Type: "unknown"})
				}
			}
		}
		ctes = append(ctes, core.RelationRef{
			Table:     name,
			Columns:   cols,
			IsVirtual: true,
		})
	}
	return ctes, subs
}

// ============================================
// CONVERT REFS -> InspectTable
// ============================================

// resolve binds the shared resolution rules to this inspector's metadata.
