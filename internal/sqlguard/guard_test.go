package sqlguard

import (
	"strings"
	"testing"
)

func TestValidateReadOnlyAllowsSelectAndCTE(t *testing.T) {
	cases := []string{
		`SELECT 1`,
		`select * from dbo.users where id = @p1;`,
		`SELECT '; DROP TABLE x' AS note FROM dbo.t`,
		`SELECT 1 AS [a;b], "update" FROM dbo.t`,
		`SELECT 1 -- ; DROP TABLE x`,
		`SELECT 1; -- trailing comment`,
		`SELECT 1 /* ; DROP TABLE x */`,
		`/* leading comment ; */ SELECT 1`,
		`WITH cte AS (SELECT 1 AS x) SELECT x FROM cte`,
		`WITH a AS (SELECT 1), b AS (SELECT 2) SELECT * FROM a CROSS JOIN b;`,
		`SELECT [insert], [drop] FROM dbo.[table;name]`,
		`SELECT 'it''s; fine' FROM dbo.t`,
		`SELECT 1 FROM dbo.t /* nested /* ; */ comment */`,
	}
	for _, sql := range cases {
		if err := Validate(sql, false); err != nil {
			t.Errorf("Validate(%q, false) = %v, want nil", sql, err)
		}
	}
}

func TestValidateReadOnlyDenies(t *testing.T) {
	cases := []string{
		`INSERT INTO dbo.t VALUES (1)`,
		`UPDATE dbo.t SET x = 1`,
		`DELETE FROM dbo.t`,
		`MERGE INTO dbo.t USING dbo.s ON 1=1 WHEN MATCHED THEN DELETE;`,
		`EXEC dbo.proc`,
		`EXECUTE sp_who`,
		`CREATE TABLE dbo.x (id int)`,
		`ALTER TABLE dbo.x ADD y int`,
		`DROP TABLE dbo.x`,
		`TRUNCATE TABLE dbo.x`,
		`GRANT SELECT ON dbo.x TO public`,
		`REVOKE SELECT ON dbo.x FROM public`,
		`DENY SELECT ON dbo.x TO public`,
		`BACKUP DATABASE app TO DISK = 'x.bak'`,
		`RESTORE DATABASE app FROM DISK = 'x.bak'`,
		`DBCC CHECKDB`,
		`USE master`,
		`SET NOCOUNT ON`,
		`DECLARE @x int`,
		`BEGIN TRAN`,
		`COMMIT`,
		`ROLLBACK`,
		`SELECT 1; SELECT 2`,
		`SELECT 1; DROP TABLE dbo.x`,
		`;SELECT 1`,
		`SELECT 1;;`,
		`SELECT * INTO dbo.new_table FROM dbo.t`,
		`SELECT id INTO #temp FROM dbo.t`,
		`WITH cte AS (SELECT 1 AS x) SELECT * INTO dbo.new_table FROM cte`,
		`WITH cte AS (SELECT * INTO #t FROM dbo.t) SELECT 1 FROM cte`,
		`WITH cte AS (SELECT 1 AS x) UPDATE dbo.t SET x = 1`,
		`WITH cte AS (SELECT 1 AS x) DELETE FROM dbo.t`,
		`WITH cte AS (SELECT 1 AS x) INSERT INTO dbo.t VALUES (1)`,
		`WITH cte AS (SELECT 1 AS x) EXEC dbo.proc`,
		`WITH cte AS (SELECT 1 AS x)`,
		``,
		`   `,
		`-- only a comment`,
		`/* only a comment */`,
		`SELECT 'unterminated`,
		`SELECT 1 /* unterminated`,
		`SELECT [unterminated`,
		`SELECT "unterminated`,
	}
	for _, sql := range cases {
		if err := Validate(sql, false); err == nil {
			t.Errorf("Validate(%q, false) = nil, want error", sql)
		}
	}
}

func TestValidateWriteAllowsDMLAndExec(t *testing.T) {
	cases := []string{
		`SELECT 1`,
		`WITH cte AS (SELECT 1 AS x) SELECT x FROM cte`,
		`INSERT INTO dbo.t (a) VALUES (@p1)`,
		`INSERT dbo.t (a) VALUES (1);`,
		`UPDATE dbo.t SET a = 1 WHERE id = @id`,
		`DELETE FROM dbo.t WHERE id = 1`,
		`MERGE INTO dbo.t USING dbo.s ON dbo.t.id = dbo.s.id WHEN MATCHED THEN UPDATE SET a = 1;`,
		`EXEC dbo.proc @id`,
		`EXECUTE dbo.proc`,
		`WITH cte AS (SELECT 1 AS x) UPDATE dbo.t SET a = 1 FROM cte WHERE dbo.t.id = cte.x`,
		`WITH cte AS (SELECT 1 AS x) DELETE FROM dbo.t WHERE EXISTS (SELECT 1 FROM cte)`,
		`WITH cte AS (SELECT 1 AS x) MERGE dbo.t AS t USING cte AS s ON t.id = s.x WHEN MATCHED THEN DELETE;`,
		`SELECT ';' -- ;`,
		`UPDATE dbo.t SET note = 'DELETE; DROP' WHERE note LIKE '%;%'`,
	}
	for _, sql := range cases {
		if err := Validate(sql, true); err != nil {
			t.Errorf("Validate(%q, true) = %v, want nil", sql, err)
		}
	}
}

func TestValidateWriteDeniesDDLAndMultiStatement(t *testing.T) {
	cases := []string{
		`CREATE TABLE dbo.x (id int)`,
		`ALTER TABLE dbo.x ADD y int`,
		`DROP TABLE dbo.x`,
		`TRUNCATE TABLE dbo.x`,
		`GRANT SELECT ON dbo.x TO public`,
		`REVOKE SELECT ON dbo.x FROM public`,
		`DENY SELECT ON dbo.x TO public`,
		`BACKUP DATABASE app TO DISK = 'x.bak'`,
		`RESTORE DATABASE app FROM DISK = 'x.bak'`,
		`DBCC CHECKDB`,
		`USE master`,
		`SET NOCOUNT ON`,
		`DECLARE @x int`,
		`BEGIN TRAN`,
		`COMMIT`,
		`ROLLBACK`,
		`WAITFOR DELAY '00:00:01'`,
		`SHUTDOWN`,
		`SELECT 1; UPDATE dbo.t SET a = 1`,
		`UPDATE dbo.t SET a = 1; UPDATE dbo.t SET a = 2`,
		`SELECT * INTO dbo.new_table FROM dbo.t`,
		`WITH cte AS (SELECT 1 AS x) SELECT * INTO dbo.new_table FROM cte`,
		`WITH cte AS (SELECT 1 AS x) CREATE TABLE dbo.x (id int)`,
		`WITH cte AS (SELECT 1 AS x) DROP TABLE dbo.x`,
		`EXEC dbo.proc; DROP TABLE dbo.x`,
		`INGEST INTO dbo.x`,
		`/* ; */ INSERT INTO dbo.t VALUES (1); /* trailing */;`,
	}
	for _, sql := range cases {
		if err := Validate(sql, true); err == nil {
			t.Errorf("Validate(%q, true) = nil, want error", sql)
		}
	}
}

func TestSemicolonInsideLiteralsAndComments(t *testing.T) {
	sql := `SELECT ';' AS a, [;] AS b /* ; */ -- ;
FROM dbo.t;`
	if err := Validate(sql, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := Validate(strings.Replace(sql, "FROM dbo.t;", "FROM dbo.t; SELECT 1", 1), false); err == nil {
		t.Fatal("multi-statement after literal/comment should be rejected")
	}
}

func TestValidatorErrorsDoNotEchoSQL(t *testing.T) {
	secret := "super-secret-literal"
	err := Validate(`SELECT * INTO x FROM t WHERE p = '`+secret+`'; DROP TABLE y`, false)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error echoed SQL content: %v", err)
	}
}
