package search

// AppendSQLForTest expõe appendSQL para testes de integração de outros pacotes.
func (f PageFilter) AppendSQLForTest(sql string, args []any) (string, []any) {
	return f.appendSQL(sql, args)
}
