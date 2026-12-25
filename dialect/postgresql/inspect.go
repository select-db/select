package postgresql

import (
	"maps"
	"slices"
	"strings"

	core "github.com/selectDb/dialect/core"
	pg "github.com/selectDb/dialect/postgresql/parser"

	antlr "github.com/antlr4-go/antlr/v4"
)

// Inspector analyzes SQL statements and extracts structured information
type Inspector struct {
	dialect  *Dialect
	meta     core.Metadata
	resolver core.Resolver
}

// NewInspector creates a new PostgreSQL statement inspector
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

// Inspect analyzes SQL and returns structured results for each statement
func (i *Inspector) Inspect(sql string) []core.InspectStatement {
	reads, _ := i.inspectScript(sql)
	return reads
}

// inspectScript is Inspect, also reporting whether the parser read the script
// whole, which is what readBody tells SQL from PL/pgSQL by.
func (i *Inspector) inspectScript(sql string) ([]core.InspectStatement, bool) {
	if strings.TrimSpace(sql) == "" {
		return nil, true
	}

	lexer := i.dialect.CreateLexer(sql)
	tokenStream := antlr.NewCommonTokenStream(lexer, 0)
	parser := pg.NewPostgreSQLParser(tokenStream)
	parser.RemoveErrorListeners()
	syntax := core.NewSyntaxErrors()
	parser.AddErrorListener(syntax)

	statements := topLevelStatements(parser)
	if len(statements) == 0 {
		return []core.InspectStatement{core.UnknownStatement()}, false
	}

	results := make([]core.InspectStatement, 0, len(statements))
	for idx, stmt := range statements {
		read := core.OrUnknown(i.inspectStatement(stmt))

		from, to := core.TokenSpan(tokenStream, statements, idx)
		syntax.Cover(stmt, from, to)

		// A call that reaches the server itself is not covered by the four row
		// actions, and neither is a statement we could not read.
		read = core.SalvageOrUnreadable(read, syntax, from, to)
		if callsHostFunction(tokenStream, from, to) {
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

	return results, !syntax.Any()
}

// topLevelStatements returns the statement nodes the parser produced, or nil.
func topLevelStatements(parser *pg.PostgreSQLParser) []pg.IStmtContext {
	root := parser.Root()
	if root == nil {
		return nil
	}
	stmtBlock := root.Stmtblock()
	if stmtBlock == nil {
		return nil
	}
	stmtMulti := stmtBlock.Stmtmulti()
	if stmtMulti == nil {
		return nil
	}
	return stmtMulti.AllStmt()
}

// inspectStatement dispatches to the appropriate handler based on statement type
func (i *Inspector) inspectStatement(stmt pg.IStmtContext) *core.InspectStatement {
	if stmt == nil {
		return nil
	}

	// EXPLAIN reports what the server knows about the rows a statement would
	// touch, so it takes the rights that statement takes.
	if explainStmt := stmt.Explainstmt(); explainStmt != nil {
		return i.inspectExplainable(explainStmt.Explainablestmt())
	}

	// Handle SELECT statements
	if selectStmt := stmt.Selectstmt(); selectStmt != nil {
		return i.inspectTopLevelSelect(selectStmt)
	}

	// Handle INSERT statements
	if insertStmt := stmt.Insertstmt(); insertStmt != nil {
		return i.inspectInsert(insertStmt)
	}

	// Handle UPDATE statements
	if updateStmt := stmt.Updatestmt(); updateStmt != nil {
		return i.inspectUpdate(updateStmt)
	}

	// Handle DELETE statements
	if deleteStmt := stmt.Deletestmt(); deleteStmt != nil {
		return i.inspectDelete(deleteStmt)
	}

	if mergeStmt := stmt.Mergestmt(); mergeStmt != nil {
		return i.inspectMerge(mergeStmt)
	}

	if truncateStmt := stmt.Truncatestmt(); truncateStmt != nil {
		return i.inspectTruncate(truncateStmt)
	}

	if dropStmt := stmt.Dropstmt(); dropStmt != nil {
		return i.inspectDrop(dropStmt)
	}

	if alterStmt := stmt.Altertablestmt(); alterStmt != nil {
		return i.inspectAlterTable(alterStmt)
	}

	if createStmt := stmt.Createstmt(); createStmt != nil {
		return i.inspectCreate(createStmt)
	}

	if createAsStmt := stmt.Createasstmt(); createAsStmt != nil {
		return i.inspectCreateFrom(targetName(createAsStmt.Create_as_target()), createAsStmt.Selectstmt())
	}

	if viewStmt := stmt.Viewstmt(); viewStmt != nil {
		return i.inspectCreateFrom(viewStmt.Qualified_name(), viewStmt.Selectstmt())
	}

	if matViewStmt := stmt.Creatematviewstmt(); matViewStmt != nil {
		return i.inspectCreateFrom(targetName(matViewStmt.Create_mv_target()), matViewStmt.Selectstmt())
	}

	if copyStmt := stmt.Copystmt(); copyStmt != nil {
		return i.inspectCopy(copyStmt)
	}

	// PREPARE names a statement the session runs later by name. Naming it is
	// administration, and the body still reads and writes what it says: manage
	// is not a right to read rows, so EXECUTE cannot be a way around select.
	if prepareStmt := stmt.Preparestmt(); prepareStmt != nil {
		read := core.NestUnderUnknown(i.inspectPreparable(prepareStmt.Preparablestmt()))
		return &read
	}

	// A DO block runs the statements of its body as part of running the block,
	// and a routine body runs them whenever the routine is called. Writing the
	// body is administration, and the statements in it still read and write
	// what they name: manage is not a right to read or write rows.
	if doStmt := stmt.Dostmt(); doStmt != nil {
		read := core.NestUnderUnknown(i.bodyStatements(blockBodies(doStmt.Dostmt_opt_list()))...)
		return &read
	}

	if funcStmt := stmt.Createfunctionstmt(); funcStmt != nil {
		reads := i.bodyStatements(routineBodies(funcStmt.Createfunc_opt_list()))
		read := core.NestUnderUnknown(append(reads, i.atomicBodyReads(funcStmt.Createfunc_opt_list())...)...)
		return &read
	}

	// CREATE SCHEMA carries its elements as parse nodes rather than as text, so
	// the query a view among them is defined as is read here the same way the
	// same CREATE VIEW on its own is.
	if schemaStmt := stmt.Createschemastmt(); schemaStmt != nil {
		read := core.NestUnderUnknown(i.schemaElementReads(schemaStmt.Optschemaeltlist())...)
		return &read
	}

	if txnStmt := stmt.Transactionstmt(); txnStmt != nil && !endsAPreparedTransaction(txnStmt) {
		read := core.TransactionStatement()
		return &read
	}

	// No branch above reads this statement, so it takes manage for whatever it
	// does. The reads nested in it are still reads: manage is not a right to
	// read rows, so each of those tables needs its own select.
	read := core.NestUnderUnknown(i.extractEmbeddedSubqueries(stmt)...)
	return &read
}

// endsAPreparedTransaction reports whether a transaction statement is one of
// the two-phase commit forms. PREPARE TRANSACTION leaves a transaction holding
// its locks after the session is gone, and COMMIT PREPARED and ROLLBACK
// PREPARED end one by name, whichever session opened it. That reaches outside
// the session, so those three keep the floor.
func endsAPreparedTransaction(stmt pg.ITransactionstmtContext) bool {
	return stmt.PREPARE() != nil || stmt.PREPARED() != nil
}

// inspectSelect analyzes a SELECT statement, including all UNION/INTERSECT/EXCEPT branches.
func (i *Inspector) inspectSelect(selectStmt pg.ISelectstmtContext) *core.InspectStatement {
	if selectStmt == nil {
		return nil
	}
	if selectNoParens := selectStmt.Select_no_parens(); selectNoParens != nil {
		return i.inspectSelectNoParens(selectNoParens)
	}
	if selectWithParens := selectStmt.Select_with_parens(); selectWithParens != nil {
		return i.inspectSelectWithParens(selectWithParens)
	}
	return nil
}

// inspectSelectNoParens analyzes a select_no_parens, processing all UNION/INTERSECT/EXCEPT branches.
func (i *Inspector) inspectSelectNoParens(selectNoParens pg.ISelect_no_parensContext) *core.InspectStatement {
	// CTEs are defined at the statement level and shared across all UNION branches.
	var ctes []core.RelationRef
	var cteSubqueries []core.InspectStatement
	if withClause := selectNoParens.With_clause(); withClause != nil {
		ctes, cteSubqueries = i.extractCTEsWithSubqueries(withClause)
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

	// Process every branch of UNION / INTERSECT / EXCEPT independently so that
	// column-to-table resolution uses only that branch's FROM clause.
	tookOutputs := false
	if selectClause := selectNoParens.Select_clause(); selectClause != nil {
		for _, intersect := range selectClause.AllSimple_select_intersect() {
			for _, primary := range intersect.AllSimple_select_pramary() {
				branch := i.inspectSelectPrimary(primary, selectNoParens, ctes, cteSubqueries, cteToSubqueryMap)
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
	}

	tail := i.extractTailSubqueries(selectNoParens)
	i.resolver.DropCTETables(tail, ctes)
	result.Subqueries = append(result.Subqueries, tail...)

	// The branches read the tail against their own relations, which is what
	// resolves a name a derived table gave. A bare name is read again here,
	// against the tables the statement ended up reading, which is what
	// resolves one the derived table passed straight through.
	result.Where = core.MergeInspectFields(result.Where,
		i.tailClauseFields(selectNoParens, core.RelationRefsOf(result), core.Scope{}))

	result.Where = core.DistinctTestsProjection(
		core.DedupsRows(selectNoParens, compoundOperators, pg.PostgreSQLParserALL),
		result.Where, result.Fields)

	return result
}

// inspectTopLevelSelect inspects a SELECT written as a statement of its own.
// SELECT ... INTO builds a table, the same as CREATE TABLE ... AS SELECT, so it
// takes manage for the table it makes and select for the rows it reads. The
// wrapping happens once, here, so that a nested select keeps the shape its
// consumers resolve columns through.
func (i *Inspector) inspectTopLevelSelect(stmt pg.ISelectstmtContext) *core.InspectStatement {
	read := i.inspectSelect(stmt)
	if !selectsInto(stmt) {
		return read
	}
	wrapped := core.NestUnderUnknown(core.OrUnknown(read))
	return &wrapped
}

// selectsInto reports whether any INTO clause appears under tree. The clause
// hangs off different nodes for INTO, INTO TEMP and INTO STRICT, so the whole
// statement is searched rather than one spelling.
func selectsInto(tree antlr.Tree) bool {
	if _, ok := tree.(pg.IInto_clauseContext); ok {
		return true
	}
	for _, child := range tree.GetChildren() {
		if child != nil && selectsInto(child) {
			return true
		}
	}
	return false
}

// extractTailSubqueries collects the subqueries in the clauses that sit after
// every UNION branch rather than inside one. ORDER BY, LIMIT, OFFSET and FETCH
// FIRST each take an expression, and the server runs a subquery in all four.
func (i *Inspector) extractTailSubqueries(selectNoParens pg.ISelect_no_parensContext) []core.InspectStatement {
	if selectNoParens == nil {
		return nil
	}
	var subqueries []core.InspectStatement
	if sort := selectNoParens.Opt_sort_clause(); sort != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(sort)...)
	}
	// select_limit carries LIMIT, OFFSET and FETCH FIRST together; the opt_
	// variant is the same rule where the grammar makes the whole clause
	// optional.
	if limit := selectNoParens.Select_limit(); limit != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(limit)...)
	}
	if limit := selectNoParens.Opt_select_limit(); limit != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(limit)...)
	}
	return core.AsFilter(subqueries)
}

// inspectSelectPrimary analyzes a single simple_select_pramary, one branch of a
// UNION. tail is the ORDER BY and LIMIT that sit after every branch: they are
// read here, once per branch, because the names in them resolve against a
// branch's own relations and against what its derived tables return.
func (i *Inspector) inspectSelectPrimary(
	primary pg.ISimple_select_pramaryContext,
	tail pg.ISelect_no_parensContext,
	ctes []core.RelationRef,
	cteSubqueries []core.InspectStatement,
	cteToSubqueryMap map[string]*core.InspectStatement,
) *core.InspectStatement {
	if primary == nil {
		return nil
	}

	// A branch is not always a target list. A parenthesized query and the TABLE
	// shorthand both read tables, and neither reaches the target-list path.
	if nested := primary.Select_with_parens(); nested != nil {
		return i.inspectSelectWithParens(nested)
	}
	if primary.TABLE() != nil {
		return i.inspectTableShorthand(primary.Relation_expr())
	}
	// A VALUES list reads no table of its own, but the server evaluates every
	// subquery in its rows.
	if values := primary.Values_clause(); values != nil {
		return &core.InspectStatement{Operation: core.InspectOpSelect, Subqueries: i.extractEmbeddedSubqueries(values)}
	}

	relationRefs, subqueryColumns := i.extractRelationRefsFromPrimary(primary)

	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}

	where, whereSubqueries := i.extractWhereFieldsFromPrimary(primary, relationRefs, scope)

	// A derived table reading a CTE reports it as a table of its own, and it is
	// not one out here. The drop mutates what it is given, so the subqueries go
	// in one slice and the from ones are read back as its prefix.
	fromSubqueries := i.extractFromSubqueriesFromPrimary(primary)
	subqueries := slices.Concat(fromSubqueries, whereSubqueries,
		i.extractSelectListSubqueries(primary), i.extractBranchClauseSubqueries(primary))
	i.resolver.DropCTETables(subqueries, ctes)
	fromSubqueries = subqueries[:len(fromSubqueries)]

	allSubqueries := slices.Concat(cteSubqueries, fromSubqueries)
	fields := i.extractSelectFieldsWithResolution(primary, relationRefs, ctes, subqueryColumns, allSubqueries, cteToSubqueryMap)

	tables := i.resolver.Tables(relationRefs, scope)
	for _, subq := range allSubqueries {
		tables = core.MergeInspectTables(tables, subq.Tables)
	}

	tested := core.MergeInspectFields(where, i.branchClauseFields(primary, relationRefs, scope, fields))
	tested = core.MergeInspectFields(tested,
		i.fromFields(core.TreeOrNil(primary.From_clause()), relationRefs, scope))
	tested = core.MergeInspectFields(tested, i.tailClauseFields(tail, relationRefs, scope))

	return &core.InspectStatement{
		Operation:  core.InspectOpSelect,
		Tables:     tables,
		Fields:     fields,
		Where:      i.resolver.ThroughVirtual(tested, relationRefs, scope, allSubqueries),
		Subqueries: subqueries,
		Outputs:    i.selectOutputs(primary, relationRefs, scope),
	}
}

// testedFields are the columns a clause names to choose, group or order rows
// rather than to return them, collected exactly as a WHERE's are. The listener
// does not descend into subqueries, which are collected in their own right.
func (i *Inspector) testedFields(tree antlr.ParseTree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if tree == nil {
		return nil
	}
	listener := &whereColumnExtractorListener{
		BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
		inspector:                    i,
		relationRefs:                 refs,
		scope:                        scope,
		fields:                       []core.InspectField{},
		seenFields:                   make(map[string]bool),
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, tree)
	return listener.fields
}

// fromCallArgs are the argument lists of the functions a FROM clause calls.
// `unnest(t1.c2)` reads c2 once per row and returns it expanded, so the argument
// is a read the statement is scoped by, and a subquery in it is a nested
// statement of its own. A derived table is inspected in its own right, so the
// walk stops at one rather than charging its names out here.
//
// The whole call node stands for its arguments: func_table is a
// func_expr_windowless, which the grammar gives no accessor to reach inside of,
// and the alias that names the call's columns is a sibling of it.
func fromCallArgs(tree antlr.Tree) []antlr.ParseTree {
	var args []antlr.ParseTree
	for _, call := range core.CollectOutside[pg.IFunc_tableContext, pg.ISelect_with_parensContext](tree) {
		args = append(args, call)
	}
	for _, call := range core.CollectOutside[pg.IXmltableContext, pg.ISelect_with_parensContext](tree) {
		args = append(args, call)
	}
	return args
}

// fromFields are the columns a FROM clause names without returning them,
// wherever the clause is: the FROM list of a select, or the relations an UPDATE
// or a DELETE reads. A join pairs rows on them, ON naming an expression, USING
// giving bare column names that belong to every relation carrying them and
// NATURAL naming nothing at all; a function called in the clause takes them as
// arguments.
func (i *Inspector) fromFields(tree antlr.ParseTree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if tree == nil {
		return nil
	}
	var fields []core.InspectField
	for _, args := range fromCallArgs(tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(args, refs, scope))
	}
	for _, qual := range core.CollectNodes[pg.IJoin_qualContext](tree) {
		if list := qual.Name_list(); list != nil {
			names := make([]string, 0, len(list.AllName()))
			for _, name := range list.AllName() {
				names = append(names, i.dialect.NormalizeIdentifier(name.GetText()))
			}
			fields = core.MergeInspectFields(fields, i.resolver.NamedColumns(names, refs, scope))
			continue
		}
		fields = core.MergeInspectFields(fields, i.testedFields(qual, refs, scope))
	}
	for _, joined := range core.CollectNodes[pg.IJoined_tableContext](tree) {
		if joined.NATURAL() != nil {
			fields = core.MergeInspectFields(fields, i.resolver.SharedColumns(refs, scope))
			break
		}
	}
	return fields
}

// branchClauseFields are the columns the clauses of one branch name without
// returning: DISTINCT ON, GROUP BY, HAVING and a named window.
func (i *Inspector) branchClauseFields(primary pg.ISimple_select_pramaryContext, refs []core.RelationRef, scope core.Scope, projection []core.InspectField) []core.InspectField {
	if primary == nil {
		return nil
	}
	var fields []core.InspectField
	for _, clause := range []antlr.ParseTree{
		core.TreeOrNil(primary.Distinct_clause()),
		core.TreeOrNil(primary.Group_clause()),
		core.TreeOrNil(primary.Having_clause()),
		core.TreeOrNil(primary.Window_clause()),
	} {
		fields = core.MergeInspectFields(fields, i.testedFields(clause, refs, scope))
	}
	fields = core.MergeInspectFields(fields, i.overAndFilterFields(primary, refs, scope))
	return core.DistinctTestsProjection(plainDistinct(primary.Distinct_clause()), fields, projection)
}

// overAndFilterFields are the columns an OVER or a FILTER names where the
// clause is written inline on a result column rather than as a WINDOW clause
// of its own. Both order or choose the rows an aggregate counts, so what they
// name is tested even where the column itself is never returned.
func (i *Inspector) overAndFilterFields(tree antlr.Tree, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	var fields []core.InspectField
	for _, over := range core.CollectNodes[pg.IOver_clauseContext](tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(over, refs, scope))
	}
	for _, filter := range core.CollectNodes[pg.IFilter_clauseContext](tree) {
		fields = core.MergeInspectFields(fields, i.testedFields(filter, refs, scope))
	}
	return fields
}

// compoundOperators are the set operators whose plain form collapses duplicate
// rows.
var compoundOperators = []int{
	pg.PostgreSQLParserUNION,
	pg.PostgreSQLParserINTERSECT,
	pg.PostgreSQLParserEXCEPT,
}

// plainDistinct reports whether a DISTINCT clause collapses rows on the whole
// projection. DISTINCT ON collapses on the expressions it names instead, and
// those are read as tested columns in their own right.
func plainDistinct(clause pg.IDistinct_clauseContext) bool {
	return clause != nil && clause.ON() == nil
}

// tailClauseFields are the columns ORDER BY, LIMIT and OFFSET name. They sit
// after every branch of a compound select rather than inside one.
func (i *Inspector) tailClauseFields(selectNoParens pg.ISelect_no_parensContext, refs []core.RelationRef, scope core.Scope) []core.InspectField {
	if selectNoParens == nil {
		return nil
	}
	var fields []core.InspectField
	for _, clause := range []antlr.ParseTree{
		core.TreeOrNil(selectNoParens.Opt_sort_clause()),
		core.TreeOrNil(selectNoParens.Select_limit()),
		core.TreeOrNil(selectNoParens.Opt_select_limit()),
	} {
		fields = core.MergeInspectFields(fields, i.testedFields(clause, refs, scope))
	}
	return fields
}

// extractBranchClauseSubqueries collects the subqueries in the clauses of a
// branch that are neither the FROM list, the target list nor the WHERE. All
// four take an expression, and the server runs a subquery in each.
func (i *Inspector) extractBranchClauseSubqueries(primary pg.ISimple_select_pramaryContext) []core.InspectStatement {
	if primary == nil {
		return nil
	}
	var subqueries []core.InspectStatement
	if distinct := primary.Distinct_clause(); distinct != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(distinct)...)
	}
	if group := primary.Group_clause(); group != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(group)...)
	}
	if having := primary.Having_clause(); having != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(having)...)
	}
	// A window named here rather than written inline: the target-list walk
	// reaches OVER (...), not WINDOW w AS (...).
	if window := primary.Window_clause(); window != nil {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(window)...)
	}
	return core.AsFilter(subqueries)
}

// inspectTableShorthand analyzes TABLE t1, which is SELECT * FROM t1.
func (i *Inspector) inspectTableShorthand(relation pg.IRelation_exprContext) *core.InspectStatement {
	unknown := core.UnknownStatement()
	if relation == nil {
		return &unknown
	}
	schema, table := i.resolveQualifiedName(relation.Qualified_name())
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

// inspectInsert analyzes an INSERT statement.
func (i *Inspector) inspectInsert(stmt pg.IInsertstmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpInsert}

	// Resolve target table (schema, name). Error recovery leaves no target on
	// syntax this grammar rejects, such as SQLite's INSERT OR REPLACE.
	target := stmt.Insert_target()
	if target == nil {
		return nil
	}
	schema, tableName := i.resolveQualifiedName(target.Qualified_name())
	if tableName == "" {
		return nil
	}
	result.Tables = []core.InspectTable{{Name: tableName, Schema: schema}}

	rest := stmt.Insert_rest()
	if rest == nil {
		return result
	}

	result.Fields = i.insertedColumns(rest.Insert_column_list(), schema, tableName)

	ctes, cteBodies := i.inspectWithClause(stmt.Opt_with_clause())
	result.Subqueries = append(result.Subqueries, cteBodies...)

	// INSERT ... SELECT: the grammar always wraps the source as a Selectstmt.
	// When the source reads anything, attach it as a subquery. A VALUES list
	// reads nothing of its own, so the reads in its rows stand under the insert.
	source := rest.Selectstmt()
	if values := soleValuesClause(source); values != nil {
		result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(values)...)
	} else if sub := i.inspectSelect(source); core.CarriesRead(sub) {
		result.Subqueries = append(result.Subqueries, *sub)
	}

	// An ON CONFLICT clause chooses which rows it updates and reads values into
	// them, both against the target table, so what it names is tested and a
	// subquery in either is a read of its own.
	conflict := stmt.Opt_on_conflict()
	result.Where = core.MergeInspectFields(result.Where,
		i.testedFields(core.TreeOrNil(conflict),
			[]core.RelationRef{{Table: tableName, Schema: schema}}, core.Scope{}))
	if conflict != nil {
		result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(conflict)...)
	}

	// DO UPDATE rewrites the row it conflicts with, so the row that was there
	// does not survive and insert alone is not the right the statement needs.
	// DO NOTHING leaves it exactly as it was.
	if conflict != nil && conflict.UPDATE() != nil {
		core.AlsoPerforms(result, core.InspectOpUpdate,
			i.assignedFields(conflict.Set_clause_list(), schema, tableName))
	}

	i.addReturningFields(result, stmt.Returning_clause(), schema, tableName)

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	return result
}

// soleValuesClause returns the VALUES list a query is, or nil when the query
// is anything more: a CTE, a set operation or a tail clause.
func soleValuesClause(stmt pg.ISelectstmtContext) pg.IValues_clauseContext {
	if stmt == nil {
		return nil
	}
	query := stmt.Select_no_parens()
	if query == nil || query.With_clause() != nil || query.Opt_sort_clause() != nil ||
		query.Select_limit() != nil || query.For_locking_clause() != nil || query.Select_clause() == nil {
		return nil
	}
	intersects := query.Select_clause().AllSimple_select_intersect()
	if len(intersects) != 1 {
		return nil
	}
	primaries := intersects[0].AllSimple_select_pramary()
	if len(primaries) != 1 {
		return nil
	}
	return primaries[0].Values_clause()
}

// insertedColumns are the columns an insert list names, or every column of the
// table where it names none, which is what an insert without a list writes.
func (i *Inspector) insertedColumns(list pg.IInsert_column_listContext, schema, table string) []core.InspectField {
	if list == nil {
		return core.TableFields(i.meta, schema, table, i.dialect)
	}
	return namedColumns(i.dialect, list.AllInsert_column_item(), schema, table)
}

// namedColumns are the columns a list of names spells out. INSERT and COPY
// reach a column name through different grammar nodes.
func namedColumns[T interface{ Colid() pg.IColidContext }](dialect *Dialect, items []T, schema, table string) []core.InspectField {
	var fields []core.InspectField
	for _, item := range items {
		colID := item.Colid()
		if colID == nil {
			continue
		}
		fields = append(fields, core.InspectField{
			Name:   dialect.NormalizeIdentifier(colID.GetText()),
			Table:  table,
			Schema: schema,
		})
	}
	return fields
}

// assignedFields are the columns a SET list writes, which is what a role
// holding update on some of the table's columns is checked against.
func (i *Inspector) assignedFields(
	list pg.ISet_clause_listContext,
	schema, table string,
) []core.InspectField {
	if list == nil {
		return nil
	}
	var fields []core.InspectField
	for _, clause := range list.AllSet_clause() {
		target := clause.Set_target()
		if target == nil || target.Colid() == nil {
			continue
		}
		// The column, not the subscript or the field after it: a grant names
		// c2, and SET c2[1] writes c2.
		fields = append(fields, core.InspectField{
			Name:   i.dialect.NormalizeIdentifier(target.Colid().GetText()),
			Table:  table,
			Schema: schema,
		})
	}
	return fields
}

// inspectExplainable reads the statement an EXPLAIN wraps. Every form the
// grammar allows there is listed: a form left out resolves to nothing, and the
// floor that catches it takes manage without the read the statement does, so
// wrapping a statement in EXPLAIN would ask for less than the statement does.
func (i *Inspector) inspectExplainable(stmt pg.IExplainablestmtContext) *core.InspectStatement {
	if stmt == nil {
		return nil
	}
	switch {
	case stmt.Selectstmt() != nil:
		return i.inspectTopLevelSelect(stmt.Selectstmt())
	case stmt.Insertstmt() != nil:
		return i.inspectInsert(stmt.Insertstmt())
	case stmt.Updatestmt() != nil:
		return i.inspectUpdate(stmt.Updatestmt())
	case stmt.Deletestmt() != nil:
		return i.inspectDelete(stmt.Deletestmt())
	case stmt.Createasstmt() != nil:
		as := stmt.Createasstmt()
		return i.inspectCreateFrom(targetName(as.Create_as_target()), as.Selectstmt())
	case stmt.Creatematviewstmt() != nil:
		mv := stmt.Creatematviewstmt()
		return i.inspectCreateFrom(targetName(mv.Create_mv_target()), mv.Selectstmt())
	case stmt.Declarecursorstmt() != nil:
		return i.inspectTopLevelSelect(stmt.Declarecursorstmt().Selectstmt())
	}
	return nil
}

// addReturningFields records the columns a RETURNING clause hands back. They
// are read from the target table and reach the caller's rows, so a rule hiding
// one has to find it here as it would in a select.
func (i *Inspector) addReturningFields(
	result *core.InspectStatement,
	ret pg.IReturning_clauseContext,
	schema, table string,
) {
	if ret == nil {
		return
	}
	targetList := ret.Target_list()
	if targetList == nil {
		return
	}
	// A relation named inside a returning expression is read, the same way one
	// in a select list is, whether or not the write touches it.
	result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(targetList)...)
	refs := []core.RelationRef{{Table: table, Schema: schema}}
	columns := core.TableFields(i.meta, schema, table, i.dialect)
	var returned []core.InspectField
	for _, el := range targetList.AllTarget_el() {
		if star, ok := el.(*pg.Target_starContext); ok && star.STAR() != nil {
			returned = core.MergeInspectFields(returned, columns)
			continue
		}
		field := i.extractFieldFromTarget(el, refs, nil, nil, nil)
		if field == nil {
			continue
		}
		// "t1.*" reaches here as a field named for the star rather than for a
		// column, the same shape the select path resolves through
		// QualifiedStar. RETURNING names the target table or nothing.
		if field.Name == "*" {
			returned = core.MergeInspectFields(returned, columns)
			continue
		}
		returned = core.MergeInspectFields(returned, []core.InspectField{*field})
	}
	// RETURNING hands rows back, and rows handed back are a read whatever
	// wrote them. They stay out of the write's own fields, which are the
	// columns it stores.
	core.AlsoPerforms(result, core.InspectOpSelect, returned)
}

// inspectTruncate analyzes a TRUNCATE statement.
func (i *Inspector) inspectTruncate(stmt pg.ITruncatestmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpTruncate}
	if list := stmt.Relation_expr_list(); list != nil {
		for _, rel := range list.AllRelation_expr() {
			schema, table := i.resolveQualifiedName(rel.Qualified_name())
			if table != "" {
				result.Tables = append(result.Tables, core.InspectTable{Name: table, Schema: schema})
			}
		}
	}
	return result
}

// inspectDrop analyzes a DROP TABLE statement.
// Only TABLE drops are handled; other DROP variants (INDEX, VIEW, etc.) return op only.
func (i *Inspector) inspectDrop(stmt pg.IDropstmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpDrop}
	if nameList := stmt.Any_name_list(); nameList != nil {
		for _, anyName := range nameList.AllAny_name() {
			schema, table := i.resolveAnyName(anyName)
			if table != "" {
				result.Tables = append(result.Tables, core.InspectTable{Name: table, Schema: schema})
			}
		}
	}
	return result
}

// inspectAlterTable analyzes an ALTER TABLE statement.
func (i *Inspector) inspectAlterTable(stmt pg.IAltertablestmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpAlter}
	if rel := stmt.Relation_expr(); rel != nil {
		schema, table := i.resolveQualifiedName(rel.Qualified_name())
		if table != "" {
			result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
		}
	}
	return result
}

// inspectCreate analyzes a CREATE TABLE statement.
func (i *Inspector) inspectCreate(stmt pg.ICreatestmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpCreate}
	// AllQualified_name returns [new_table] or [new_table, of_type], first is the table being created.
	if names := stmt.AllQualified_name(); len(names) > 0 {
		schema, table := i.resolveQualifiedName(names[0])
		if table != "" {
			result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
		}
	}
	return result
}

// createTarget is the node naming what a CREATE creates. CREATE TABLE ... AS
// and CREATE MATERIALIZED VIEW spell it as different grammar rules.
type createTarget interface {
	Qualified_name() pg.IQualified_nameContext
}

func targetName(target createTarget) pg.IQualified_nameContext {
	if target == nil {
		return nil
	}
	return target.Qualified_name()
}

// inspectCreateFrom analyzes CREATE TABLE ... AS, CREATE VIEW and CREATE
// MATERIALIZED VIEW: creating it needs manage, reading the query still needs
// select on what the query reads.
func (i *Inspector) inspectCreateFrom(name pg.IQualified_nameContext, source pg.ISelectstmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpCreate}
	if schema, table := i.resolveQualifiedName(name); table != "" {
		result.Tables = []core.InspectTable{{Name: table, Schema: schema}}
	}
	if source != nil {
		result.Subqueries = []core.InspectStatement{core.OrUnknown(i.inspectSelect(source))}
	}
	return result
}

// inspectCopy analyzes COPY, which moves rows over a channel see does not mediate,
// so it needs manage, and still select or insert on the columns it moves.
func (i *Inspector) inspectCopy(stmt pg.ICopystmtContext) *core.InspectStatement {
	if source := stmt.Preparablestmt(); source != nil {
		result := core.NestUnderUnknown(i.inspectPreparable(source))
		return &result
	}
	schema, table := i.resolveQualifiedName(stmt.Qualified_name())
	if table == "" {
		result := core.UnknownStatement()
		return &result
	}
	op := core.InspectOpSelect
	if from := stmt.Copy_from(); from != nil && from.FROM() != nil {
		op = core.InspectOpInsert
	}
	var fields []core.InspectField
	if list := stmt.Opt_column_list(); list != nil && list.Columnlist() != nil {
		fields = namedColumns(i.dialect, list.Columnlist().AllColumnElem(), schema, table)
	} else {
		// A COPY without a column list moves every column, as an insert without one does.
		fields = core.TableFields(i.meta, schema, table, i.dialect)
	}
	result := core.NestUnderUnknown(core.InspectStatement{
		Operation: op,
		Tables:    []core.InspectTable{{Name: table, Schema: schema}},
		Fields:    fields,
	})
	return &result
}

// inspectPreparable inspects a statement nested inside another one: a CTE body,
// a COPY source or a PREPARE body. A nested write is still a write.
func (i *Inspector) inspectPreparable(stmt pg.IPreparablestmtContext) core.InspectStatement {
	if stmt == nil {
		return core.UnknownStatement()
	}
	switch {
	case stmt.Selectstmt() != nil:
		return core.OrUnknown(i.inspectSelect(stmt.Selectstmt()))
	case stmt.Insertstmt() != nil:
		return core.OrUnknown(i.inspectInsert(stmt.Insertstmt()))
	case stmt.Updatestmt() != nil:
		return core.OrUnknown(i.inspectUpdate(stmt.Updatestmt()))
	case stmt.Deletestmt() != nil:
		return core.OrUnknown(i.inspectDelete(stmt.Deletestmt()))
	case stmt.Mergestmt() != nil:
		return core.OrUnknown(i.inspectMerge(stmt.Mergestmt()))
	}
	return core.UnknownStatement()
}

// bodyStatements is what the statements of a procedural body require, read out
// of the string constants carrying it.
func (i *Inspector) bodyStatements(bodies []pg.ISconstContext) []core.InspectStatement {
	// A body carried inside a body is not read again, which bounds the recursion.
	if i.resolver.InBody {
		return nil
	}
	var reads []core.InspectStatement
	for _, body := range bodies {
		reads = append(reads, i.readBody(bodyText(body))...)
	}
	return reads
}

// opensAStatement are the token types a statement of a body can follow: the
// terminator and the keywords that open a block. Anywhere else is the middle of
// a construct, where a parse that happens to succeed reads something the body
// does not say.
var opensAStatement = map[int]bool{
	pg.PostgreSQLLexerSEMI:    true,
	pg.PostgreSQLLexerBEGIN_P: true,
	pg.PostgreSQLLexerTHEN:    true,
	pg.PostgreSQLLexerELSE:    true,
	pg.PostgreSQLLexerLOOP:    true,
}

// readBody is what the SQL statements of a procedural body require. PL/pgSQL is
// not SQL, so a body handed to the grammar whole stops at the first construct
// the grammar does not know and reports the statements before it as all there
// were. Each run between two terminators is read from its innermost start
// outwards instead: the statement is the shortest fragment that parses, and a
// longer one carries the construct wrapped around it. A run nothing parses
// reports nothing, since what error recovery salvages out of PL/pgSQL names
// tables the body never read.
func (i *Inspector) readBody(text string) []core.InspectStatement {
	stream := antlr.NewCommonTokenStream(i.dialect.CreateLexer(text), antlr.TokenDefaultChannel)
	stream.Fill()
	tokens := core.DefaultChannelTokens(stream)

	var reads []core.InspectStatement
	for idx := 0; idx <= len(tokens); idx++ {
		end := idx
		for end < len(tokens) && tokens[end].GetTokenType() != pg.PostgreSQLLexerSEMI {
			end++
		}
		var starts []int
		for at := idx; at < end; at++ {
			if at == idx || opensAStatement[tokens[at-1].GetTokenType()] {
				starts = append(starts, at)
			}
		}
		for at := len(starts) - 1; at >= 0; at-- {
			text := stream.GetTextFromTokens(tokens[starts[at]], tokens[end-1])
			// PERFORM is a SELECT whose rows are discarded, and it reads what the SELECT reads.
			if tokens[starts[at]].GetTokenType() == pg.PostgreSQLLexerPERFORM && starts[at]+1 < end {
				text = "SELECT " + stream.GetTextFromTokens(tokens[starts[at]+1], tokens[end-1])
			}
			inner := NewInspector(i.dialect, i.meta)
			inner.resolver.InBody = true
			fragment, whole := inner.inspectScript(text)
			if whole {
				reads = append(reads, fragment...)
				break
			}
		}
		idx = end
	}
	return reads
}

// bodyText is the SQL a string constant holds. The parser's own
// GetRoutineBodyString takes one character too many off a plain string, which
// turns the last name in the body into a table nobody holds a grant on. An
// escape or a unicode string reports nothing and keeps the floor.
func bodyText(sconst pg.ISconstContext) string {
	anyconst := sconst.Anysconst()
	if anyconst == nil {
		return ""
	}
	if plain := anyconst.StringConstant(); plain != nil {
		raw := plain.GetText()
		if len(raw) < 2 {
			return ""
		}
		return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
	}
	var dollarQuoted strings.Builder
	for _, part := range anyconst.AllDollarText() {
		dollarQuoted.WriteString(part.GetText())
	}
	return dollarQuoted.String()
}

// blockBodies are the code strings of a DO block. LANGUAGE takes its own branch
// of the grammar, so every sconst here is code.
func blockBodies(list pg.IDostmt_opt_listContext) []pg.ISconstContext {
	if list == nil {
		return nil
	}
	var bodies []pg.ISconstContext
	for _, item := range list.AllDostmt_opt_item() {
		if body := item.Sconst(); body != nil {
			bodies = append(bodies, body)
		}
	}
	return bodies
}

// routineBodies are the definition strings of a CREATE FUNCTION or CREATE
// PROCEDURE. A compiled language writes a file name and a symbol there instead,
// and neither parses as a statement naming a table.
func routineBodies(list pg.ICreatefunc_opt_listContext) []pg.ISconstContext {
	if list == nil {
		return nil
	}
	var bodies []pg.ISconstContext
	for _, item := range list.AllCreatefunc_opt_item() {
		if as := item.Func_as(); as != nil {
			bodies = append(bodies, as.AllSconst()...)
		}
	}
	return bodies
}

// atomicBodyReads is what a BEGIN ATOMIC body requires. It is parsed with the
// statement rather than carried as text, and a RETURN reads what its expression does.
func (i *Inspector) atomicBodyReads(list pg.ICreatefunc_opt_listContext) []core.InspectStatement {
	if list == nil {
		return nil
	}
	var reads []core.InspectStatement
	for _, item := range list.AllCreatefunc_opt_item() {
		for _, body := range item.AllRoutine_body_stmt() {
			if stmt := body.Stmt(); stmt != nil {
				if read := i.inspectStatement(stmt); read != nil {
					reads = append(reads, *read)
				}
				continue
			}
			if expr := body.A_expr(); expr != nil {
				reads = append(reads, i.extractEmbeddedSubqueries(expr)...)
			}
		}
	}
	return reads
}

// schemaElementReads is what the elements of a CREATE SCHEMA require. A view is
// the only element carrying a query; the others name objects the schema is
// created with, and creating those is what the block's own manage covers.
func (i *Inspector) schemaElementReads(list pg.IOptschemaeltlistContext) []core.InspectStatement {
	if list == nil {
		return nil
	}
	var reads []core.InspectStatement
	for _, element := range list.AllSchema_stmt() {
		view := element.Viewstmt()
		if view == nil {
			continue
		}
		reads = append(reads, core.OrUnknown(i.inspectCreateFrom(view.Qualified_name(), view.Selectstmt())))
	}
	return reads
}

// resolveAnyName extracts (schema, table) from an any_name node (used in DROP statements).
// any_name = colid attrs? where attrs = ('.' attr_name)*
func (i *Inspector) resolveAnyName(anyName pg.IAny_nameContext) (schema, table string) {
	if anyName == nil {
		return "", ""
	}
	defaultSchema := core.GetDefaultSchema(i.meta)
	colId := anyName.Colid()
	if colId == nil {
		return "", ""
	}
	first := i.dialect.NormalizeIdentifier(colId.GetText())
	if attrs := anyName.Attrs(); attrs != nil {
		attrNames := attrs.AllAttr_name()
		if len(attrNames) > 0 {
			return first, i.dialect.NormalizeIdentifier(attrNames[0].GetText())
		}
	}
	return i.resolver.SchemaFor(defaultSchema, first), first
}

// resolveQualifiedName extracts (schema, table) from a qualified_name node. A
// bare name resolves through the resolver, so a write target and a FROM
// relation cannot answer differently for one name.
func (i *Inspector) resolveQualifiedName(q pg.IQualified_nameContext) (schema, table string) {
	if q == nil {
		return "", ""
	}
	defaultSchema := core.GetDefaultSchema(i.meta)
	colId := q.Colid()
	if colId == nil {
		return "", ""
	}
	if indirection := q.Indirection(); indirection != nil {
		schema = i.dialect.NormalizeIdentifier(colId.GetText())
		els := indirection.AllIndirection_el()
		if len(els) > 0 {
			if attr := els[0].Attr_name(); attr != nil {
				table = i.dialect.NormalizeIdentifier(attr.GetText())
			}
		}
	} else {
		table = i.dialect.NormalizeIdentifier(colId.GetText())
		schema = i.resolver.SchemaFor(defaultSchema, table)
	}
	return schema, table
}

// inspectUpdate analyzes an UPDATE statement.
func (i *Inspector) inspectUpdate(stmt pg.IUpdatestmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpUpdate}

	// Resolve target table from relation_expr_opt_alias.
	relOptAlias := stmt.Relation_expr_opt_alias()
	if relOptAlias == nil {
		return nil
	}
	schema, tableName := i.resolveQualifiedName(relOptAlias.Relation_expr().Qualified_name())
	if tableName == "" {
		return nil
	}
	result.Tables = []core.InspectTable{{Name: tableName, Schema: schema}}

	ctes, cteBodies := i.inspectWithClause(stmt.Opt_with_clause())
	result.Subqueries = append(result.Subqueries, cteBodies...)

	// The target table ref used for column resolution.
	targetRef := core.RelationRef{Table: tableName, Schema: schema, Alias: i.targetAlias(relOptAlias)}
	whereRefs := []core.RelationRef{targetRef}

	fromClause := stmt.From_clause()
	if fromClause != nil {
		reads, sourceRefs := i.readSources(fromClause.From_list(), ctes)
		result.Subqueries = append(result.Subqueries, reads...)
		whereRefs = append(whereRefs, sourceRefs...)
	}

	// Collect SET columns from set_clause_list.
	var stored []core.InspectField
	if setList := stmt.Set_clause_list(); setList != nil {
		result.Fields = i.assignedFields(setList, schema, tableName)
		for _, clause := range setList.AllSet_clause() {
			if expr := clause.A_expr(); expr != nil {
				stored = core.MergeInspectFields(stored,
					i.testedFields(expr, whereRefs, core.Scope{CTEs: ctes}))
				result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(expr)...)
			}
		}
	}

	// WHERE clause fields.
	if whereClause := stmt.Where_or_current_clause(); whereClause != nil {
		if expr := whereClause.A_expr(); expr != nil {
			listener := &whereColumnExtractorListener{
				BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
				inspector:                    i,
				relationRefs:                 whereRefs,
				fields:                       []core.InspectField{},
				seenFields:                   make(map[string]bool),
			}
			antlr.ParseTreeWalkerDefault.Walk(listener, expr)
			result.Where = listener.fields

			// Subqueries embedded in WHERE.
			result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(expr)...)
		}
	}

	result.Where = core.MergeInspectFields(result.Where,
		i.fromFields(core.TreeOrNil(fromClause), whereRefs, core.Scope{CTEs: ctes}))
	// A column on the right of an assignment is read and its value stored, so
	// it belongs with what the statement reads without returning it.
	result.Where = core.MergeInspectFields(result.Where, stored)

	i.addReturningFields(result, stmt.Returning_clause(), schema, tableName)

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	return result
}

// aliased is a node naming a relation's alias. An UPDATE or DELETE target and
// a MERGE's target or source spell it as different grammar rules.
type aliased interface {
	Colid() pg.IColidContext
}

// targetAlias is the name a relation goes by in the rest of the statement.
// Without it a column qualified with the alias resolves to no table, and a
// column that resolves to no table is checked against nothing.
func (i *Inspector) targetAlias(rel aliased) string {
	if rel == nil || rel.Colid() == nil {
		return ""
	}
	return i.dialect.NormalizeIdentifier(rel.Colid().GetText())
}

// inspectDelete analyzes a DELETE statement.
func (i *Inspector) inspectDelete(stmt pg.IDeletestmtContext) *core.InspectStatement {
	result := &core.InspectStatement{Operation: core.InspectOpDelete}

	relOptAlias := stmt.Relation_expr_opt_alias()
	if relOptAlias == nil {
		return nil
	}
	schema, tableName := i.resolveQualifiedName(relOptAlias.Relation_expr().Qualified_name())
	if tableName == "" {
		return nil
	}
	result.Tables = []core.InspectTable{{Name: tableName, Schema: schema}}

	ctes, cteBodies := i.inspectWithClause(stmt.Opt_with_clause())
	result.Subqueries = append(result.Subqueries, cteBodies...)

	whereRefs := []core.RelationRef{{Table: tableName, Schema: schema, Alias: i.targetAlias(relOptAlias)}}
	usingClause := stmt.Using_clause()
	if usingClause != nil {
		reads, sourceRefs := i.readSources(usingClause.From_list(), ctes)
		result.Subqueries = append(result.Subqueries, reads...)
		whereRefs = append(whereRefs, sourceRefs...)
	}

	if whereClause := stmt.Where_or_current_clause(); whereClause != nil {
		if expr := whereClause.A_expr(); expr != nil {
			listener := &whereColumnExtractorListener{
				BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
				inspector:                    i,
				relationRefs:                 whereRefs,
				fields:                       []core.InspectField{},
				seenFields:                   make(map[string]bool),
			}
			antlr.ParseTreeWalkerDefault.Walk(listener, expr)
			result.Where = listener.fields
			result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(expr)...)
		}
	}

	result.Where = core.MergeInspectFields(result.Where,
		i.fromFields(core.TreeOrNil(usingClause), whereRefs, core.Scope{CTEs: ctes}))

	i.addReturningFields(result, stmt.Returning_clause(), schema, tableName)

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	return result
}

// inspectMerge analyzes MERGE, which writes its target with whatever its WHEN
// clauses name and reads the source it matches rows against, so it takes the
// rights an UPDATE ... FROM of the same shape takes.
func (i *Inspector) inspectMerge(stmt pg.IMergestmtContext) *core.InspectStatement {
	target, source := mergeRelations(stmt)
	schema, table := i.resolveQualifiedName(target.name)
	if table == "" {
		return nil
	}

	ctes, cteBodies := i.extractCTEsWithSubqueries(stmt.With_clause())
	result := &core.InspectStatement{
		Operation:  core.InspectOpUnknown,
		Tables:     []core.InspectTable{{Name: table, Schema: schema}},
		Subqueries: cteBodies,
	}

	scope := core.Scope{CTEs: ctes}
	refs := []core.RelationRef{{Table: table, Schema: schema, Alias: i.targetAlias(target.alias)}}

	if query := stmt.Select_with_parens(); query != nil {
		result.Subqueries = append(result.Subqueries, core.OrUnknown(i.inspectSelectWithParens(query)))
	} else if sourceSchema, sourceTable := i.resolveQualifiedName(source.name); sourceTable != "" {
		ref := core.RelationRef{Table: sourceTable, Schema: sourceSchema, Alias: i.targetAlias(source.alias)}
		refs = append(refs, ref)
		if tables := i.resolver.Tables([]core.RelationRef{ref}, scope); len(tables) > 0 {
			result.Subqueries = append(result.Subqueries,
				core.InspectStatement{Operation: core.InspectOpSelect, Tables: tables})
		}
	}

	// ON chooses the rows, a WHEN guard narrows them, and an assignment stores
	// what it read. No such column comes back to the caller, so each is a read.
	clauses := []antlr.ParseTree{core.TreeOrNil(stmt.A_expr())}
	for _, clause := range stmt.AllMerge_when_clause() {
		clauses = append(clauses, clause)
	}
	for _, clause := range clauses {
		if clause == nil {
			continue
		}
		result.Where = core.MergeInspectFields(result.Where, i.testedFields(clause, refs, scope))
		result.Subqueries = append(result.Subqueries, i.extractEmbeddedSubqueries(clause)...)
	}

	// Each WHEN clause acts on the target in its own right, so the rest sit
	// beside the first: holding update is no right to have a statement delete.
	perform := func(op core.InspectOperation, fields []core.InspectField) {
		if result.Operation == core.InspectOpUnknown {
			result.Operation, result.Fields = op, fields
			return
		}
		core.AlsoPerforms(result, op, fields)
	}
	writes := i.mergeActions(stmt, schema, table)
	if writes.updates {
		perform(core.InspectOpUpdate, writes.updated)
	}
	if writes.inserts {
		perform(core.InspectOpInsert, writes.inserted)
	}
	if writes.deletes {
		// A row leaves whole, and a grant on one of its columns is no right to
		// remove it.
		perform(core.InspectOpDelete, nil)
	}
	if result.Operation == core.InspectOpUnknown {
		// Every clause does nothing, so the statement only reads what ON and the
		// guards test.
		result.Operation = core.InspectOpSelect
	}

	i.addReturningFields(result, stmt.Returning_clause(), schema, table)

	i.resolver.DropCTETables(result.Subqueries[len(cteBodies):], ctes)

	return result
}

// mergeWrites is what the WHEN clauses of a MERGE do to its target, with the
// columns of every clause that updates or inserts gathered together.
type mergeWrites struct {
	updates, inserts, deletes bool
	updated, inserted         []core.InspectField
}

// mergeActions reads the action of every WHEN clause. Error recovery leaves an
// action node behind for syntax the grammar rejects, and reading one of those
// reports an action the statement does not perform.
func (i *Inspector) mergeActions(stmt pg.IMergestmtContext, schema, table string) mergeWrites {
	var w mergeWrites
	for _, clause := range stmt.AllMerge_when_clause() {
		if node := clause.Merge_update_clause(); node != nil && node.Set_clause_list() != nil {
			w.updates = true
			w.updated = core.MergeInspectFields(w.updated, i.assignedFields(node.Set_clause_list(), schema, table))
		}
		if node := clause.Merge_insert_clause(); node != nil && node.Values_clause() != nil {
			w.inserts = true
			w.inserted = core.MergeInspectFields(w.inserted, i.insertedColumns(node.Insert_column_list(), schema, table))
		}
		if node := clause.Merge_delete_clause(); node != nil && written(node.DELETE_P()) {
			w.deletes = true
		}
	}
	return w
}

// written reports whether a token is in the statement somebody wrote. Error
// recovery invents the token a rule is missing, and an invented one carries no
// index into the stream.
func written(token antlr.TerminalNode) bool {
	return token != nil && token.GetSymbol().GetTokenIndex() >= 0
}

// mergeRelation is a relation a MERGE names, with the alias the rest of the
// statement calls it by.
type mergeRelation struct {
	name  pg.IQualified_nameContext
	alias pg.IAlias_clauseContext
}

// mergeRelations splits a MERGE's relations at USING: what comes before is the
// target it writes, what comes after is the source it reads. Both are the same
// grammar rule, so their order is the only thing telling them apart.
func mergeRelations(stmt pg.IMergestmtContext) (target, source mergeRelation) {
	side := &target
	for _, child := range stmt.GetChildren() {
		switch node := child.(type) {
		case antlr.TerminalNode:
			if node.GetSymbol().GetTokenType() == pg.PostgreSQLParserUSING {
				side = &source
			}
		case pg.IQualified_nameContext:
			side.name = node
		case pg.IAlias_clauseContext:
			side.alias = node
		}
	}
	return target, source
}

// extractRelationRefsFromPrimary extracts table references from a simple_select_pramary.
func (i *Inspector) extractRelationRefsFromPrimary(primary pg.ISimple_select_pramaryContext) ([]core.RelationRef, map[string][]core.Column) {
	if primary == nil {
		return nil, nil
	}
	fromClause := primary.From_clause()
	if fromClause == nil {
		return nil, nil
	}
	fw := &fromWalker{dialect: i.dialect, meta: i.meta}
	return fw.walk(fromClause.From_list())
}

// extractSelectFieldsWithResolution extracts fields and resolves virtual tables to underlying tables
func (i *Inspector) extractSelectFieldsWithResolution(
	primary pg.ISimple_select_pramaryContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	subqueries []core.InspectStatement,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	fields := i.extractSelectFields(primary, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	return i.resolver.ThroughVirtual(fields, relationRefs, scope, subqueries)
}

func (i *Inspector) extractSelectFields(
	primary pg.ISimple_select_pramaryContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	targetList := primary.Target_list()
	if targetList == nil {
		if optTargetList := primary.Opt_target_list(); optTargetList != nil {
			targetList = optTargetList.Target_list()
		}
		if targetList == nil {
			return nil
		}
	}

	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	var fields []core.InspectField
	targetElements := targetList.AllTarget_el()

	for _, targetEl := range targetElements {
		// Handle SELECT *
		if starCtx, ok := targetEl.(*pg.Target_starContext); ok && starCtx.STAR() != nil {
			fields = append(fields, i.resolver.Star(relationRefs, scope)...)
			continue
		}

		// Handle regular column references (may include table.* which we detect below)
		for _, field := range i.extractFieldsFromTarget(targetEl, relationRefs, ctes, subqueryColumns, cteToSubqueryMap) {
			// Check if this is a qualified star (table.*)
			if field.Name == "*" && field.Table != "" {
				fields = append(fields, i.resolver.QualifiedStar(field.Table, relationRefs, scope)...)
				continue
			}
			fields = append(fields, field)
		}
	}

	return fields
}

// targetLabelAlias is the output name a target's AS label gives it, normalized
// and empty where there is no label.
func (i *Inspector) targetLabelAlias(t *pg.Target_labelContext) string {
	if t == nil || t.Target_alias() == nil {
		return ""
	}
	aliasCtx := t.Target_alias()
	var aliasText string
	if collabel := aliasCtx.Collabel(); collabel != nil {
		aliasText = collabel.GetText()
	} else if identifier := aliasCtx.Identifier(); identifier != nil {
		aliasText = identifier.GetText()
	}
	if aliasText == "" {
		return ""
	}
	return i.dialect.NormalizeIdentifier(aliasText)
}

// soleColumnRef returns the column reference an expression is when no operator
// or call wraps it: "c1" or "t.c1", but not "c1 + 1" or "max(c1)".
func soleColumnRef(expr antlr.Tree) pg.IColumnrefContext {
	if expr == nil {
		return nil
	}
	if cref, ok := expr.(pg.IColumnrefContext); ok {
		return cref
	}
	var only antlr.Tree
	children := 0
	for _, child := range expr.GetChildren() {
		if child == nil {
			continue
		}
		children++
		if ct, ok := child.(antlr.Tree); ok {
			only = ct
		}
	}
	if children != 1 {
		return nil
	}
	return soleColumnRef(only)
}

// selectOutputs are the names a select's target list hands up: an AS label
// where it has one, the column a bare reference names, or the columns a star
// expands to. A computed expression with no label contributes nothing, since
// its generated name is no column a join can pair on.
func (i *Inspector) selectOutputs(
	primary pg.ISimple_select_pramaryContext,
	refs []core.RelationRef,
	scope core.Scope,
) []string {
	if primary == nil {
		return nil
	}
	targetList := primary.Target_list()
	if targetList == nil && primary.Opt_target_list() != nil {
		targetList = primary.Opt_target_list().Target_list()
	}
	if targetList == nil {
		return nil
	}
	var outputs []string
	for _, targetEl := range targetList.AllTarget_el() {
		switch t := targetEl.(type) {
		case *pg.Target_starContext:
			if t.STAR() != nil {
				for _, field := range i.resolver.Star(refs, scope) {
					outputs = append(outputs, core.OutputName(field))
				}
			}
		case *pg.Target_columnrefContext:
			name, prefix := i.extractColumnInfo(t.Columnref())
			if name == "*" {
				for _, field := range i.resolver.QualifiedStar(prefix, refs, scope) {
					outputs = append(outputs, core.OutputName(field))
				}
			} else if name != "" {
				outputs = append(outputs, name)
			}
		case *pg.Target_labelContext:
			if alias := i.targetLabelAlias(t); alias != "" {
				outputs = append(outputs, alias)
				continue
			}
			if cref := soleColumnRef(t.A_expr()); cref != nil {
				if name, _ := i.extractColumnInfo(cref); name != "" {
					outputs = append(outputs, name)
				}
			}
		}
	}
	return outputs
}

// extractFieldsFromTarget extracts all fields from a target element.
// A single target element may reference multiple columns (e.g. c1 + c2, COALESCE(c1, c2)).
// The alias (if any) is attached only to the first field, it describes the output expression,
// not individual source columns.
func (i *Inspector) extractFieldsFromTarget(
	targetEl pg.ITarget_elContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) []core.InspectField {
	if targetEl == nil {
		return nil
	}

	switch t := targetEl.(type) {
	case *pg.Target_columnrefContext:
		if colRef := t.Columnref(); colRef != nil {
			name, prefix := i.extractColumnInfo(colRef)
			if f := i.resolveColumn(name, prefix, nil, relationRefs, ctes, subqueryColumns, cteToSubqueryMap); f != nil {
				if tok := colRef.GetStop(); tok != nil {
					f.StartLine = tok.GetLine()
					f.StartCol = tok.GetColumn()
					f.EndCol = tok.GetColumn() + len(tok.GetText())
				}
				return []core.InspectField{*f}
			}
		}

	case *pg.Target_labelContext:
		var alias *string
		if aliasText := i.targetLabelAlias(t); aliasText != "" {
			alias = &aliasText
		}
		if expr := t.A_expr(); expr != nil {
			cols := i.extractAllColumnsFromExpr(expr)
			var fields []core.InspectField
			for _, col := range cols {
				// Alias describes the output expression, not individual source columns.
				// Attach it only when the expression resolves to a single source column.
				var a *string
				if len(cols) == 1 {
					a = alias
				}
				if f := i.resolveColumn(col.name, col.tablePrefix, a, relationRefs, ctes, subqueryColumns, cteToSubqueryMap); f != nil {
					f.StartLine = col.line
					f.StartCol = col.col
					f.EndCol = col.endCol
					fields = append(fields, *f)
				}
			}
			return fields
		}
	}

	return nil
}

// extractFieldFromTarget is kept for callers that only need one field (RETURNING, etc.).
func (i *Inspector) extractFieldFromTarget(
	targetEl pg.ITarget_elContext,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) *core.InspectField {
	fields := i.extractFieldsFromTarget(targetEl, relationRefs, ctes, subqueryColumns, cteToSubqueryMap)
	if len(fields) == 0 {
		return nil
	}
	return &fields[0]
}

// columnRef holds a resolved column name and optional table prefix from an expression.
type columnRef struct {
	name        string
	tablePrefix string
	line        int // 1-based, 0 = unknown
	col         int // 0-based
	endCol      int // 0-based exclusive
}

// extractAllColumnsFromExpr walks an expression and returns all column references in order.
func (i *Inspector) extractAllColumnsFromExpr(expr pg.IA_exprContext) []columnRef {
	if expr == nil {
		return nil
	}
	listener := &allColumnsExtractorListener{
		BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
		inspector:                    i,
		seen:                         make(map[string]bool),
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, expr)
	return listener.cols
}

// allColumnsExtractorListener collects all column references from an expression, in order, deduplicated.
// It does not descend into embedded subqueries, those are handled separately.
type allColumnsExtractorListener struct {
	*pg.BasePostgreSQLParserListener
	inspector     *Inspector
	cols          []columnRef
	seen          map[string]bool
	subqueryDepth int
}

func (l *allColumnsExtractorListener) EnterSelect_with_parens(_ *pg.Select_with_parensContext) {
	l.subqueryDepth++
}

func (l *allColumnsExtractorListener) ExitSelect_with_parens(_ *pg.Select_with_parensContext) {
	l.subqueryDepth--
}

func (l *allColumnsExtractorListener) EnterColumnref(ctx *pg.ColumnrefContext) {
	if ctx == nil || l.subqueryDepth > 0 {
		return
	}
	name, prefix := l.inspector.extractColumnInfo(ctx)
	if name == "" {
		return
	}
	key := prefix + "." + name
	if !l.seen[key] {
		l.seen[key] = true
		ref := columnRef{name: name, tablePrefix: prefix}
		if tok := ctx.GetStop(); tok != nil {
			ref.line = tok.GetLine()
			ref.col = tok.GetColumn()
			ref.endCol = tok.GetColumn() + len(tok.GetText())
		}
		l.cols = append(l.cols, ref)
	}
}

// extractEmbeddedSubqueries walks an arbitrary AST node and returns InspectStatements
// for every select_with_parens found inside expression trees (e.g. VALUES with subqueries).
func (i *Inspector) extractEmbeddedSubqueries(ctx antlr.ParseTree) []core.InspectStatement {
	listener := &embeddedSubqueryListener{
		BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
		inspector:                    i,
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, ctx)
	return listener.results
}

type embeddedSubqueryListener struct {
	*pg.BasePostgreSQLParserListener
	inspector     *Inspector
	results       []core.InspectStatement
	subqueryDepth int
}

func (l *embeddedSubqueryListener) EnterSelect_with_parens(ctx *pg.Select_with_parensContext) {
	// Only collect direct subqueries (depth 0). Nested ones are captured recursively
	// inside each collected subquery's own inspection.
	if l.subqueryDepth == 0 {
		if sub := l.inspector.inspectSelectWithParens(ctx); core.CarriesRead(sub) {
			l.results = append(l.results, *sub)
		}
	}
	l.subqueryDepth++
}

func (l *embeddedSubqueryListener) ExitSelect_with_parens(_ *pg.Select_with_parensContext) {
	l.subqueryDepth--
}

// extractColumnInfo extracts column name and optional table prefix from a column reference
func (i *Inspector) extractColumnInfo(colRef pg.IColumnrefContext) (string, string) {
	if colRef == nil {
		return "", ""
	}

	fullText := colRef.GetText()
	if parts := core.SplitQualified(fullText, '"'); len(parts) > 1 {
		// Qualified: table.column or schema.table.column
		return i.dialect.NormalizeIdentifier(parts[len(parts)-1]), i.dialect.NormalizeIdentifier(parts[len(parts)-2])
	}

	// Unqualified column
	if colId := colRef.Colid(); colId != nil {
		return i.dialect.NormalizeIdentifier(colId.GetText()), ""
	}

	return i.dialect.NormalizeIdentifier(fullText), ""
}

// resolveColumn resolves a column name to its source table
func (i *Inspector) resolveColumn(
	columnName string,
	tablePrefix string,
	alias *string,
	relationRefs []core.RelationRef,
	ctes []core.RelationRef,
	subqueryColumns map[string][]core.Column,
	cteToSubqueryMap map[string]*core.InspectStatement,
) *core.InspectField {
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns, CTEResults: cteToSubqueryMap}
	return i.resolver.SelectColumn(columnName, tablePrefix, alias, relationRefs, scope)
}

// extractSelectListSubqueries returns InspectStatements for any scalar subqueries embedded
// in the SELECT projection (e.g. SELECT c1, (SELECT c3 FROM t2) FROM t1).
func (i *Inspector) extractSelectListSubqueries(primary pg.ISimple_select_pramaryContext) []core.InspectStatement {
	if primary == nil {
		return nil
	}
	targetList := primary.Target_list()
	if targetList == nil {
		if optTargetList := primary.Opt_target_list(); optTargetList != nil {
			targetList = optTargetList.Target_list()
		}
		if targetList == nil {
			return nil
		}
	}
	var subqueries []core.InspectStatement
	for _, targetEl := range targetList.AllTarget_el() {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(targetEl)...)
	}
	return subqueries
}

// extractWhereFieldsFromPrimary extracts column references and embedded subqueries
// from the WHERE clause of a simple_select_pramary.
func (i *Inspector) extractWhereFieldsFromPrimary(primary pg.ISimple_select_pramaryContext, relationRefs []core.RelationRef, scope core.Scope) ([]core.InspectField, []core.InspectStatement) {
	if primary == nil {
		return nil, nil
	}

	whereClause := primary.Where_clause()
	if whereClause == nil {
		return nil, nil
	}

	whereExpr := whereClause.A_expr()
	if whereExpr == nil {
		return nil, nil
	}

	listener := &whereColumnExtractorListener{
		BasePostgreSQLParserListener: &pg.BasePostgreSQLParserListener{},
		inspector:                    i,
		relationRefs:                 relationRefs,
		scope:                        scope,
		fields:                       []core.InspectField{},
		seenFields:                   make(map[string]bool),
	}
	antlr.ParseTreeWalkerDefault.Walk(listener, whereExpr)

	subqueries := core.AsFilter(i.extractEmbeddedSubqueries(whereExpr))

	return listener.fields, subqueries
}

// whereColumnExtractorListener extracts column references from WHERE expressions.
// It does not descend into subqueries, those are handled separately as InspectStatements.
type whereColumnExtractorListener struct {
	*pg.BasePostgreSQLParserListener
	inspector    *Inspector
	relationRefs []core.RelationRef
	// scope is what the statement declared, so a name a CTE or a derived
	// table returns resolves to the column behind it.
	scope         core.Scope
	fields        []core.InspectField
	seenFields    map[string]bool
	subqueryDepth int
}

func (l *whereColumnExtractorListener) EnterSelect_with_parens(_ *pg.Select_with_parensContext) {
	l.subqueryDepth++
}

func (l *whereColumnExtractorListener) ExitSelect_with_parens(_ *pg.Select_with_parensContext) {
	l.subqueryDepth--
}

func (l *whereColumnExtractorListener) EnterColumnref(ctx *pg.ColumnrefContext) {
	if ctx == nil || l.subqueryDepth > 0 {
		return
	}

	// Extract column name and table prefix
	columnName, tablePrefix := l.inspector.extractColumnInfo(ctx)

	if columnName == "" {
		return
	}

	normalizedCol := l.inspector.dialect.NormalizeIdentifier(columnName)

	// Resolve the column to its table
	var resolvedField *core.InspectField
	if tablePrefix != "" {
		resolvedField = l.inspector.resolver.Column(tablePrefix, normalizedCol, l.relationRefs)
	} else {
		resolvedField = l.inspector.resolver.UnqualifiedColumn(normalizedCol, l.relationRefs, l.scope)
	}

	// Add field if resolved and not already seen
	if resolvedField != nil {
		key := resolvedField.Schema + "." + resolvedField.Table + "." + resolvedField.Name
		if !l.seenFields[key] {
			l.seenFields[key] = true
			l.fields = append(l.fields, *resolvedField)
		}
	}
}

// inspectWithClause reads the CTEs an INSERT, UPDATE or DELETE carries.
func (i *Inspector) inspectWithClause(opt pg.IOpt_with_clauseContext) ([]core.RelationRef, []core.InspectStatement) {
	if opt == nil {
		return nil, nil
	}
	return i.extractCTEsWithSubqueries(opt.With_clause())
}

// cteNames returns the names a WITH clause declares, in the order it declares
// them, which is the order CTEScope reads.
func cteNames(withClause pg.IWith_clauseContext, normalize func(string) string) []string {
	if withClause == nil || withClause.Cte_list() == nil {
		return nil
	}
	cteElements := withClause.Cte_list().AllCommon_table_expr()
	names := make([]string, 0, len(cteElements))
	for _, cteEl := range cteElements {
		name := ""
		if cteEl != nil {
			if nameCtx := cteEl.Name(); nameCtx != nil {
				name = normalize(nameCtx.GetText())
			}
		}
		names = append(names, name)
	}
	return names
}

// extractCTEsWithSubqueries extracts CTE definitions and inspects their bodies
func (i *Inspector) extractCTEsWithSubqueries(withClause pg.IWith_clauseContext) ([]core.RelationRef, []core.InspectStatement) {
	if withClause == nil {
		return nil, nil
	}

	cteList := withClause.Cte_list()
	if cteList == nil {
		return nil, nil
	}

	cteElements := cteList.AllCommon_table_expr()
	ctes := make([]core.RelationRef, 0, len(cteElements))
	subqueries := make([]core.InspectStatement, 0, len(cteElements))

	// Names before bodies: a body cannot be walked until the clause it may refer
	// to is known.
	names := cteNames(withClause, i.dialect.NormalizeIdentifier)
	recursive := withClause.RECURSIVE() != nil

	for idx, cteEl := range cteElements {
		if cteEl == nil {
			continue
		}

		cteName := names[idx]

		// A CTE body is any preparable statement, so WITH x AS (DELETE ...) is a
		// delete the outer statement never mentions. One subquery per CTE keeps
		// the two slices index-aligned for cteToSubqueryMap.
		subqueries = append(subqueries, i.inspectPreparable(cteEl.Preparablestmt()))
		body := subqueries[len(subqueries)-1:]
		i.resolver.DropVirtual(body, core.CTEScope(names, idx, recursive))

		var cteColumns []core.Column
		for _, field := range body[0].Fields {
			cteColumns = append(cteColumns, core.Column{
				Name: field.Name,
				Type: "unknown",
			})
		}

		// Add CTE with its columns
		ctes = append(ctes, core.RelationRef{
			Table:     cteName,
			Columns:   cteColumns,
			IsVirtual: true,
		})
	}

	return ctes, subqueries
}

// extractFromSubqueriesFromPrimary extracts InspectStatements from subqueries in the FROM clause of a simple_select_pramary.
func (i *Inspector) extractFromSubqueriesFromPrimary(primary pg.ISimple_select_pramaryContext) []core.InspectStatement {
	if primary == nil {
		return nil
	}
	fromClause := primary.From_clause()
	if fromClause == nil {
		return nil
	}
	return i.extractSubqueriesFromFromList(fromClause.From_list())
}

// readSources is the read an UPDATE ... FROM or a DELETE ... USING performs on
// the relations it joins against. Those rows are read, not written, so the
// statement's own update or delete does not cover them.
func (i *Inspector) readSources(fromList pg.IFrom_listContext, ctes []core.RelationRef) ([]core.InspectStatement, []core.RelationRef) {
	if fromList == nil {
		return nil, nil
	}
	fw := &fromWalker{dialect: i.dialect, meta: i.meta}
	refs, subqueryColumns := fw.walk(fromList)

	// A relation inside a derived table is charged by the derived table's own
	// read, with the columns it names; charging it here too asks for all of it.
	var direct []core.RelationRef
	for _, ref := range refs {
		if ref.NestingLevel == 0 {
			direct = append(direct, ref)
		}
	}
	reads := i.extractSubqueriesFromFromList(fromList)
	scope := core.Scope{CTEs: ctes, Subqueries: subqueryColumns}
	if tables := i.resolver.Tables(direct, scope); len(tables) > 0 {
		reads = append(reads, core.InspectStatement{
			Operation: core.InspectOpSelect,
			Tables:    tables,
		})
	}
	return reads, refs
}

// extractSubqueriesFromFromList recursively finds subqueries in a FROM list
func (i *Inspector) extractSubqueriesFromFromList(fromList pg.IFrom_listContext) []core.InspectStatement {
	var subqueries []core.InspectStatement

	if fromList == nil {
		return subqueries
	}

	relationRefs := fromList.AllTable_ref()
	for _, relationRef := range relationRefs {
		subqueries = append(subqueries, i.extractSubqueriesFromRelationRef(relationRef)...)
	}
	for _, args := range fromCallArgs(fromList) {
		subqueries = append(subqueries, i.extractEmbeddedSubqueries(args)...)
	}

	return subqueries
}

// extractSubqueriesFromRelationRef extracts subqueries from a relation reference
func (i *Inspector) extractSubqueriesFromRelationRef(relationRef pg.ITable_refContext) []core.InspectStatement {
	var subqueries []core.InspectStatement

	if relationRef == nil {
		return subqueries
	}

	// Check for subquery (select_with_parens) directly on relation reference
	if selectWithParens := relationRef.Select_with_parens(); selectWithParens != nil {
		if subResult := i.inspectSelectWithParens(selectWithParens); subResult != nil {
			subqueries = append(subqueries, *subResult)
		}
	}

	// Check nested relation reference (parenthesized)
	if nestedTableRef := relationRef.Table_ref(); nestedTableRef != nil {
		subqueries = append(subqueries, i.extractSubqueriesFromRelationRef(nestedTableRef)...)
	}

	// Check joined tables recursively
	for _, joinedTable := range relationRef.AllJoined_table() {
		if joinedTable != nil {
			if joinedRef := joinedTable.Table_ref(); joinedRef != nil {
				subqueries = append(subqueries, i.extractSubqueriesFromRelationRef(joinedRef)...)
			}
		}
	}

	return subqueries
}

// inspectSelectWithParens inspects a parenthesized SELECT
func (i *Inspector) inspectSelectWithParens(ctx pg.ISelect_with_parensContext) *core.InspectStatement {
	if ctx == nil {
		return nil
	}

	if selectNoParens := ctx.Select_no_parens(); selectNoParens != nil {
		return i.inspectSelectNoParens(selectNoParens)
	}

	if nested := ctx.Select_with_parens(); nested != nil {
		return i.inspectSelectWithParens(nested)
	}

	return nil
}

// fromWalker extracts table references and subquery columns from a FROM clause.
// Used by the Inspector to resolve table permissions.
//
// declared are the CTE names the subqueries above this FROM clause bound. They
// reach any depth, since a derived table nested inside the body still reads the
// body's CTEs, so the walker carries them down rather than the caller.
type fromWalker struct {
	dialect  *Dialect
	meta     core.Metadata
	declared map[string]bool
}

// inside returns the walker for a subquery body whose WITH clause bound names,
// which are relations there and nowhere outside it.
func (fw *fromWalker) inside(names []string) *fromWalker {
	if len(names) == 0 {
		return fw
	}
	declared := make(map[string]bool, len(fw.declared)+len(names))
	maps.Copy(declared, fw.declared)
	for _, name := range names {
		// cteNames pads an element the parser gave no name, and the empty name
		// would then drop every relation the metadata does not know.
		if name != "" {
			declared[name] = true
		}
	}
	return &fromWalker{dialect: fw.dialect, meta: fw.meta, declared: declared}
}

func (fw *fromWalker) walk(fromList pg.IFrom_listContext) ([]core.RelationRef, map[string][]core.Column) {
	if fromList == nil {
		return nil, nil
	}

	var refs []core.RelationRef
	subqueryColumns := make(map[string][]core.Column)
	// Determine effective schema: use CurrentSchema if set, otherwise DefaultSchema
	effectiveSchema := fw.meta.CurrentSchema
	if effectiveSchema == "" {
		effectiveSchema = fw.meta.DefaultSchema
	}

	relationRefs := fromList.AllTable_ref()
	for _, relationRef := range relationRefs {
		// Process the main table reference
		if subquery := relationRef.Select_with_parens(); subquery != nil {
			// Handle subquery - create a virtual table reference
			ref := fw.processSubqueryRelationRef(relationRef, effectiveSchema)
			if ref != nil {
				refs = append(refs, *ref)
			}

			// Parse the subquery to extract its inner table references and columns
			subqueryRefs, columns := fw.parseSubqueryFromAST(subquery)
			refs = append(refs, subqueryRefs...)
			if names := fw.aliasColumnNames(relationRef); len(names) > 0 {
				columns = names
			}

			// Store columns for this subquery (use Table as key since alias is in Table field)
			if ref != nil && len(columns) > 0 && ref.Table != "" {
				subqueryColumns[ref.Table] = columns
			}
		} else {
			// Handle regular table reference
			ref := fw.processRelationRef(relationRef, effectiveSchema)
			if ref != nil {
				refs = append(refs, *ref)
			}
		}

		// Process joined tables
		joinedTables := relationRef.AllJoined_table()
		for _, joinedTable := range joinedTables {
			if joinedTableRef := joinedTable.Table_ref(); joinedTableRef != nil {
				if subquery := joinedTableRef.Select_with_parens(); subquery != nil {
					// Handle subquery in JOIN
					ref := fw.processSubqueryRelationRef(joinedTableRef, effectiveSchema)
					if ref != nil {
						refs = append(refs, *ref)
					}

					// Parse the subquery to extract its inner table references and columns
					subqueryRefs, columns := fw.parseSubqueryFromAST(subquery)
					refs = append(refs, subqueryRefs...)
					if names := fw.aliasColumnNames(joinedTableRef); len(names) > 0 {
						columns = names
					}

					// Store columns for this subquery
					// For subqueries, use Table as the key (since alias is now in Table field)
					if ref != nil && len(columns) > 0 {
						if ref.Table != "" {
							subqueryColumns[ref.Table] = columns
						}
					}
				} else {
					// Handle regular table reference in JOIN
					ref := fw.processRelationRef(joinedTableRef, effectiveSchema)
					if ref != nil {
						refs = append(refs, *ref)
					}
				}
			}
		}
	}

	return refs, subqueryColumns
}

// aliasColumnNames are the names a relation's column alias list gives it,
// "(VALUES ('x')) AS s(c2)" returning c2. They replace whatever names the
// subquery body would otherwise supply.
func (fw *fromWalker) aliasColumnNames(relationRef pg.ITable_refContext) []core.Column {
	if relationRef == nil || relationRef.Opt_alias_clause() == nil {
		return nil
	}
	aliasClause := relationRef.Opt_alias_clause().Table_alias_clause()
	if aliasClause == nil || aliasClause.Name_list() == nil {
		return nil
	}
	names := aliasClause.Name_list().AllName()
	columns := make([]core.Column, 0, len(names))
	for _, name := range names {
		if name == nil {
			continue
		}
		columns = append(columns, core.Column{
			Name:     fw.dialect.NormalizeIdentifier(name.GetText()),
			Type:     "unknown",
			Nullable: true,
		})
	}
	return columns
}

func (fw *fromWalker) parseSubqueryFromAST(subquery pg.ISelect_with_parensContext) ([]core.RelationRef, []core.Column) {
	var refs []core.RelationRef
	var columns []core.Column

	// Get the select statement from the subquery
	if selectStmt := subquery.Select_no_parens(); selectStmt != nil {
		// The FROM list sits after the whole WITH clause, so every name the
		// clause declares is a relation there, and none of them is one here.
		body := fw.inside(cteNames(selectStmt.With_clause(), fw.dialect.NormalizeIdentifier))

		// Get the FROM clause from the subquery
		selectClause := selectStmt.Select_clause()
		if selectClause != nil {
			simpleSelects := selectClause.AllSimple_select_intersect()
			if len(simpleSelects) > 0 {
				simpleSelectPrimaries := simpleSelects[0].AllSimple_select_pramary()
				if len(simpleSelectPrimaries) > 0 {
					simpleSelectPrimary := simpleSelectPrimaries[0]

					// Walked once: the walk recurses through the derived tables
					// below, so walking it twice is exponential in the nesting.
					var subqueryRelationRefs []core.RelationRef
					var nestedSubqueryColumns map[string][]core.Column
					if fromClause := simpleSelectPrimary.From_clause(); fromClause != nil {
						subqueryRelationRefs, nestedSubqueryColumns = body.walk(fromClause.From_list())
						inner := core.DropVirtualRefs(subqueryRelationRefs, body.declared, fw.dialect.NormalizeIdentifier)
						for idx := range inner {
							inner[idx].NestingLevel++
						}
						refs = append(refs, inner...)
					}

					// Get SELECT clause from the subquery to extract columns
					targetList := simpleSelectPrimary.Target_list()
					if targetList == nil {
						if optTargetList := simpleSelectPrimary.Opt_target_list(); optTargetList != nil {
							targetList = optTargetList.Target_list()
						}
					}

					if targetList != nil {
						// Extract columns from the target list
						targetElements := targetList.AllTarget_el()

						for _, targetEl := range targetElements {
							// Handle SELECT * specially
							if starCtx, ok := targetEl.(*pg.Target_starContext); ok && starCtx.STAR() != nil {
								// Expand SELECT * to all columns from all tables
								for _, ref := range subqueryRelationRefs {
									// Check if this is a virtual table (subquery alias)
									if ref.Schema == "" && nestedSubqueryColumns != nil {
										if vtabCols, ok := nestedSubqueryColumns[ref.Table]; ok {
											// Use columns from virtual table
											columns = append(columns, vtabCols...)
											continue
										}
									}
									// Regular table - lookup in metadata
									columns = append(columns, core.GetColumnsForTableAsColumns(fw.meta, ref.Schema, ref.Table, fw.dialect)...)
								}
							} else {
								column := fw.processTargetElementToColumn(targetEl, subqueryRelationRefs)
								if column != nil {
									columns = append(columns, *column)
								}
							}
						}
					}
				}
			}
		}
	}

	return refs, columns
}

func (fw *fromWalker) processTargetElementToColumn(
	targetEl pg.ITarget_elContext,
	relationRefs []core.RelationRef,
) *core.Column {
	if targetEl == nil {
		return nil
	}

	// Handle different types of target elements
	switch t := targetEl.(type) {
	case *pg.Target_starContext:
		// SELECT * - return nil as this is handled elsewhere
		return nil
	case *pg.Target_columnrefContext:
		if colRef := t.Columnref(); colRef != nil {
			cols := fw.dialect.processColumnRef(colRef, relationRefs, fw.meta)
			if len(cols) == 0 {
				return nil
			}
			c := cols[0]
			return &c
		}
	case *pg.Target_labelContext:
		// Target with label (alias)
		if expr := t.A_expr(); expr != nil {
			// Get the alias
			alias := fw.extractAliasFromTargetLabel(t)

			// Try to extract column name from expression
			if columnRef := fw.extractColumnRefFromExpression(expr); columnRef != nil {
				columnName := fw.extractColumnNameFromColumnRef(columnRef)
				if columnName != "" {
					// Use alias if present, otherwise use column name
					finalName := alias
					if finalName == "" {
						finalName = columnName
					}

					// Look up column type from metadata
					columnType := "unknown"
					nullable := true

					// Try to find the column in metadata
					for _, schema := range fw.meta.Schemas {
						for _, table := range schema.Tables {
							for _, col := range table.Columns {
								if fw.dialect.NormalizeIdentifier(col.Name) == fw.dialect.NormalizeIdentifier(columnName) {
									columnType = col.Type
									nullable = col.Nullable
									break
								}
							}
						}
					}

					return &core.Column{
						Name:     finalName,
						Type:     columnType,
						Nullable: nullable,
					}
				}
			}

			// Fallback: create a column with the alias
			if alias != "" {
				return &core.Column{
					Name:     alias,
					Type:     "unknown",
					Nullable: true,
				}
			}
		}
	default:
		// Fallback: use the text content
		if text := targetEl.GetText(); text != "" {
			return &core.Column{
				Name:     fw.dialect.NormalizeIdentifier(text),
				Type:     "unknown",
				Nullable: true,
			}
		}
	}

	return nil
}

// extractColumnNameFromColumnRef extracts the column name from a column reference

func (fw *fromWalker) extractColumnNameFromColumnRef(columnRef pg.IColumnrefContext) string {
	if columnRef == nil {
		return ""
	}

	// First try to get the full text of the column reference
	fullText := columnRef.GetText()
	if strings.Contains(fullText, ".") {
		// Extract the column name (last part after dot)
		parts := strings.Split(fullText, ".")
		if len(parts) > 1 {
			return fw.dialect.NormalizeIdentifier(strings.TrimSpace(parts[len(parts)-1]))
		}
	}

	// Fallback: get the column ID directly
	if colId := columnRef.Colid(); colId != nil {
		return fw.dialect.NormalizeIdentifier(colId.GetText())
	}

	return ""
}

// extractAliasFromTargetLabel extracts the alias from a target label

func (fw *fromWalker) extractAliasFromTargetLabel(targetLabel *pg.Target_labelContext) string {
	if targetLabel == nil {
		return ""
	}

	// Get the label text
	if alias := targetLabel.Target_alias(); alias != nil {
		aliasText := alias.GetText()
		// Remove "AS" prefix if present (case insensitive)
		aliasText = strings.TrimSpace(aliasText)
		if len(aliasText) > 2 && strings.ToUpper(aliasText[:2]) == "AS" {
			aliasText = aliasText[2:]
		}
		// Trim whitespace again after removing AS
		aliasText = strings.TrimSpace(aliasText)
		return fw.dialect.NormalizeIdentifier(aliasText)
	}

	return ""
}

// extractColumnRefFromExpression extracts a column reference from an expression

func (fw *fromWalker) extractColumnRefFromExpression(expr pg.IA_exprContext) pg.IColumnrefContext {
	if expr == nil {
		return nil
	}

	// For now, return nil as creating proper column reference contexts is complex
	// We'll handle this differently in the calling code
	return nil
}

func (fw *fromWalker) processSubqueryRelationRef(relationRef pg.ITable_refContext, defaultSchema string) *core.RelationRef {
	if relationRef == nil {
		return nil
	}

	// Get subquery alias and track position
	alias := ""
	availableFromPos := -1
	if aliasClause := relationRef.Opt_alias_clause(); aliasClause != nil {
		if tableAliasClause := aliasClause.Table_alias_clause(); tableAliasClause != nil {
			if tableAlias := tableAliasClause.Table_alias(); tableAlias != nil {
				alias = fw.dialect.NormalizeIdentifier(tableAlias.GetText())
				// Subquery becomes available right after the alias token
				if stop := tableAlias.GetStop(); stop != nil {
					availableFromPos = stop.GetTokenIndex() + 1
				}
			}
		}
	}

	// For subqueries, use the alias as the Table field if present
	// This matches the expected behavior in references_test.go
	tableName := alias
	if tableName == "" {
		tableName = "" // Keep empty if no alias
	}

	return &core.RelationRef{
		Schema:        "",        // Subqueries don't have schemas
		Table:         tableName, // Use alias as table name for subqueries
		Alias:         "",
		IsVirtual:     true,
		ScopeStartPos: availableFromPos,
		ScopeEndPos:   -1, // Available until end of query
	}
}

func (fw *fromWalker) processRelationRef(relationRef pg.ITable_refContext, defaultSchema string) *core.RelationRef {
	if relationRef == nil {
		return nil
	}

	relationExpr := relationRef.Relation_expr()
	if relationExpr == nil {
		return nil
	}

	qualifiedName := relationExpr.Qualified_name()
	if qualifiedName == nil {
		return nil
	}

	// Parse qualified name (schema.table)
	colId := qualifiedName.Colid()
	if colId == nil {
		return nil
	}

	var schema, table string
	var qualified bool
	var nameLine, nameCol, nameEndCol int
	if indirection := qualifiedName.Indirection(); indirection != nil {
		// This is schema.table format
		qualified = true
		schema = fw.dialect.NormalizeIdentifier(colId.GetText())
		indirectionEls := indirection.AllIndirection_el()
		if len(indirectionEls) > 0 {
			if attrName := indirectionEls[0].Attr_name(); attrName != nil {
				table = fw.dialect.NormalizeIdentifier(attrName.GetText())
				if tok := attrName.GetStop(); tok != nil {
					nameLine = tok.GetLine()
					nameCol = tok.GetColumn()
					nameEndCol = tok.GetColumn() + len(tok.GetText())
				}
			}
		}
	} else {
		// This is just table name
		table = fw.dialect.NormalizeIdentifier(colId.GetText())
		schema = defaultSchema
		if tok := colId.GetStop(); tok != nil {
			nameLine = tok.GetLine()
			nameCol = tok.GetColumn()
			nameEndCol = tok.GetColumn() + len(tok.GetText())
		}
	}

	// Parse table alias and track position
	alias := ""
	availableFromPos := -1
	if aliasClause := relationRef.Opt_alias_clause(); aliasClause != nil {
		if tableAliasClause := aliasClause.Table_alias_clause(); tableAliasClause != nil {
			if tableAlias := tableAliasClause.Table_alias(); tableAlias != nil {
				normalized := fw.dialect.NormalizeIdentifier(tableAlias.GetText())
				// Filter out reserved keywords (keyword pollution fix)
				// Keywords are typically stored in uppercase, so check both normalized and uppercase
				reservedKeywords := fw.dialect.GetReservedKeywords()
				aliasUpper := strings.ToUpper(normalized)
				if reservedKeywords == nil || (!reservedKeywords[normalized] && !reservedKeywords[aliasUpper]) {
					alias = normalized
					// Table becomes available right after the alias token
					if stop := tableAlias.GetStop(); stop != nil {
						availableFromPos = stop.GetTokenIndex() + 1
					}
				}
				// If it's a keyword, leave alias as empty string and don't set availableFromPos
			}
		}
	} else {
		// If no alias, available right after the table name
		if stop := relationRef.GetStop(); stop != nil {
			availableFromPos = stop.GetTokenIndex() + 1
		}
	}

	return &core.RelationRef{
		Schema:        schema,
		Table:         table,
		Alias:         alias,
		Qualified:     qualified,
		ScopeStartPos: availableFromPos,
		ScopeEndPos:   -1, // Available until end of query (will be refined for subqueries)
		Line:          nameLine,
		Col:           nameCol,
		EndCol:        nameEndCol,
	}
}

// columnRefQualifiersAndField parses columnref: colid followed by optional indirection (.attr_name)+.
// The last attribute is the column name; preceding segments (colid + prior attrs) are qualifiers.
func (d *Dialect) columnRefQualifiersAndField(colRef pg.IColumnrefContext) (qualifiers []string, fieldName string, ok bool) {
	if colRef == nil {
		return nil, "", false
	}
	colid := colRef.Colid()
	if colid == nil {
		return nil, "", false
	}
	first := d.colidSegmentName(colid)
	if first == "" {
		return nil, "", false
	}

	ind := colRef.Indirection()
	if ind == nil {
		return nil, first, true
	}

	var attrNames []string
	for _, el := range ind.AllIndirection_el() {
		if el == nil || el.DOT() == nil {
			continue
		}
		an := el.Attr_name()
		if an == nil {
			continue
		}
		cl := an.Collabel()
		if cl == nil {
			continue
		}
		seg := d.collabelSegmentName(cl)
		if seg == "" {
			continue
		}
		attrNames = append(attrNames, seg)
	}
	if len(attrNames) == 0 {
		return nil, first, true
	}

	qualifiers = append([]string{first}, attrNames[:len(attrNames)-1]...)
	fieldName = attrNames[len(attrNames)-1]
	return qualifiers, fieldName, true
}

func (d *Dialect) colidSegmentName(colid pg.IColidContext) string {
	if colid == nil {
		return ""
	}
	if id := colid.Identifier(); id != nil {
		return d.NormalizeIdentifier(id.GetText())
	}
	if uk := colid.Unreserved_keyword(); uk != nil {
		return d.NormalizeIdentifier(uk.GetText())
	}
	if cn := colid.Col_name_keyword(); cn != nil {
		return d.NormalizeIdentifier(cn.GetText())
	}
	if pk := colid.Plsql_unreserved_keyword(); pk != nil {
		return d.NormalizeIdentifier(pk.GetText())
	}
	if colid.LEFT() != nil {
		return d.NormalizeIdentifier(colid.LEFT().GetText())
	}
	if colid.RIGHT() != nil {
		return d.NormalizeIdentifier(colid.RIGHT().GetText())
	}
	return d.NormalizeIdentifier(strings.TrimSpace(colid.GetText()))
}

func (d *Dialect) collabelSegmentName(cl pg.ICollabelContext) string {
	if cl == nil {
		return ""
	}
	if id := cl.Identifier(); id != nil {
		return d.NormalizeIdentifier(id.GetText())
	}
	if uk := cl.Unreserved_keyword(); uk != nil {
		return d.NormalizeIdentifier(uk.GetText())
	}
	if cn := cl.Col_name_keyword(); cn != nil {
		return d.NormalizeIdentifier(cn.GetText())
	}
	if tf := cl.Type_func_name_keyword(); tf != nil {
		return d.NormalizeIdentifier(tf.GetText())
	}
	if rk := cl.Reserved_keyword(); rk != nil {
		return d.NormalizeIdentifier(rk.GetText())
	}
	if pk := cl.Plsql_unreserved_keyword(); pk != nil {
		return d.NormalizeIdentifier(pk.GetText())
	}
	return d.NormalizeIdentifier(strings.TrimSpace(cl.GetText()))
}

func (d *Dialect) processColumnRef(
	colRef pg.IColumnrefContext,
	relationRefs []core.RelationRef,
	meta core.Metadata,
) []core.Column {
	if colRef == nil {
		return nil
	}
	qualifiers, fieldName, ok := d.columnRefQualifiersAndField(colRef)
	if !ok || fieldName == "" {
		return nil
	}
	return core.ResolveColumnFromRelationRefs(qualifiers, fieldName, relationRefs, meta, d)
}

// resolve binds the shared resolution rules to this inspector's metadata.
