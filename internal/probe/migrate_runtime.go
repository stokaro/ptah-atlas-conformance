package probe

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"ptah.run/dbschema"
)

const migrateRuntimeProbeName = "migrate-runtime"

type migrateRuntimeCheck func(string) Result

type sqliteRevisionFact struct {
	Version         string
	Description     string
	Applied         int
	Total           int
	OperatorVersion string
}

type migrateRuntimeTarget struct {
	Label string
	URL   string
}

// MigrateRuntimeRun carries one migrate-runtime tier run: the observations, and
// the Atlas oracle they were measured against.
type MigrateRuntimeRun struct {
	// Results are the tier's observations, in check order.
	Results []Result
	// AtlasVersion is the resolved binary's own `atlas version` line. It is
	// empty exactly when the oracle could not be established, which is the
	// condition a caller refuses to write a report on: the atlas.version pin
	// records which release should have run, and only this records which one
	// did. A report stamped from the pin alone cannot be audited after the
	// fact, because it reads identically whichever binary produced it.
	AtlasVersion string
	// AtlasBinary is the path the oracle resolved to. It is reported to the
	// operator and deliberately kept out of the committed report: it differs
	// between a developer checkout and the runner, and the staleness gate
	// byte-compares that file.
	AtlasBinary string
}

// RunMigrateRuntime runs live migration-runtime conformance checks against
// deterministic local databases. These checks inspect database state directly,
// rather than treating successful CLI exit as sufficient evidence. Atlas-form
// commands run on the ptah-compat binary (the only Atlas-shaped surface since
// stokaro/ptah#850); Ptah-native `migrations ...` checks run on the main
// `ptah` binary.
func RunMigrateRuntime() MigrateRuntimeRun {
	atlasBin := resolveCEGatingBinary(DefaultAtlasBinary())
	atlasVersion, err := validatePinnedAtlasBinary(atlasBin)
	if err != nil {
		return MigrateRuntimeRun{
			Results: []Result{migrateRuntimeFail("atlas-runtime-oracle", "atlas-version", err)},
		}
	}
	compatBin, err := ptahCompatAtlasBinary()
	if err != nil {
		return MigrateRuntimeRun{AtlasVersion: atlasVersion, AtlasBinary: atlasBin,
			Results: []Result{{migrateRuntimeProbeName, "atlas migrate", "build", Fail,
				"could not build the Ptah compatibility CLI to probe migrate runtime behavior: " + oneLine(err.Error()), ""}}}
	}
	nativeBin, err := ptahBinary()
	if err != nil {
		return MigrateRuntimeRun{AtlasVersion: atlasVersion, AtlasBinary: atlasBin,
			Results: []Result{{migrateRuntimeProbeName, "ptah migrations", "build", Fail,
				"could not build the Ptah CLI to probe migrate runtime behavior: " + oneLine(err.Error()), ""}}}
	}

	checks := []migrateRuntimeCheck{
		func(bin string) Result {
			return atlasProjectConfigApplyOracle(bin, atlasBin)
		},
		sqliteMigrateApplyRecordsState,
		sqliteMigrateApplyDryRunReadsStoredState,
		func(string) Result { return sqliteNativeMigrateUpDryRunReadsStoredState(nativeBin) },
		sqliteMigrateApplyDryRunLeavesFreshTargetUninitialized,
		sqliteMigrateDownDryRunReadsStoredState,
		sqliteMigrateDownMissingBodyPreservesState,
		sqliteMigrateTxModeAllDiagnosticUsesAvailableFlags,
		sqliteMigrateApplyCheckpointFreshBootstrap,
		sqliteMigrateApplyCheckpointPreExistingSkips,
		sqliteMigrateApplyUpstreamPartialCheckpoint,
		sqliteMigrateApplyTamperedSumRefuses,
		sqliteMigrateApplyUnhashedDirRefuses,
		sqliteMigrateSetRepairsRevisionState,
		sqliteMigrateApplyTxModeAllRollsBack,
		sqliteMigrateApplyTxModeFileKeepsPriorFiles,
		sqliteMigrateApplyTxModeNoneKeepsPartialStatement,
		sqliteMigrateApplyTxtarChecksGate,
		sqliteMigrateApplyTxtarChecksErrorGate,
		sqliteMigrateApplyTxtarNamedChecksOneOf,
		sqliteMigrateApplyTxtarNamedChecksArchiveOrder,
		sqliteMigrateApplyTxtarOneOfFailure,
		sqliteMigrateApplyTxtarEmptyOneOfFailure,
		sqliteMigrateApplyTxtarMultiRowFailure,
		sqliteMigrateApplyTxtarMultiColumnFailure,
		sqliteMigrateApplyTxtarZeroRowFailure,
		sqliteMigrateStatusToleratesRevisionMetadataRow,
		sqliteMigrateDownFailureRecordsRepairState,
		func(bin string) Result { return sqliteMigrateApplyDuplicateVersion(bin, atlasBin) },
		func(string) Result { return migrationsImportGolangMigrate(nativeBin) },
		func(string) Result { return migrationsImportGoose(nativeBin) },
		func(string) Result { return migrationsImportFlyway(nativeBin) },
		func(string) Result { return migrationsImportLiquibase(nativeBin) },
		func(string) Result { return lintSarifShape(nativeBin) },
	}
	for _, target := range configuredMigrateRuntimeTargets(os.Getenv) {
		switch target.Label {
		case "postgres":
			checks = append(checks,
				func(bin string) Result { return postgresMigrateApplyCustomRevisionsSchema(bin, target.URL) },
				func(bin string) Result { return postgresMigrateApplyDryRunReadsStoredState(bin, target.URL) },
				func(bin string) Result {
					return postgresMigrateNoTransactionConcurrentIndex(bin, atlasBin, target.URL)
				},
				func(bin string) Result { return postgresMigrateTxtarCheckEscapeString(bin, target.URL) },
				func(bin string) Result { return postgresMigrateTxtarCheckSessionIsolation(bin, target.URL) },
				func(string) Result { return postgresGenerateDiffSkipDropTable(nativeBin, target.URL) },
			)
			pgURL := target.URL
			for i := range planningCatalog {
				c := planningCatalog[i]
				checks = append(checks, func(bin string) Result { return c.runPostgres(bin, pgURL) })
			}
		case "mysql", "mariadb":
			label := target.Label
			checks = append(checks,
				func(bin string) Result { return mysqlMigrateApplyRecordsState(bin, target.URL, label) },
				func(bin string) Result { return mysqlMigrateApplyDryRunReadsStoredState(bin, target.URL, label) },
				func(bin string) Result { return mysqlMigrateTxtarCheckCommentSemantics(bin, target.URL, label) },
				func(bin string) Result { return mysqlMigrateTxtarCheckHiddenStatements(bin, target.URL, label) },
				func(bin string) Result { return mysqlMigrateTxtarCheckNumericBody(bin, target.URL, label) },
			)
			if label == "mariadb" {
				checks = append(checks, func(bin string) Result { return mariadbModifiedCheckPlan(bin, atlasBin, target.URL) })
			}
		}
	}
	out := gooseMigrateIntegrityOracle(compatBin, atlasBin)
	out = append(out, sqliteMigrateFileTxModeOracle(compatBin, nativeBin, atlasBin)...)
	out = slices.Grow(out, len(checks))
	for _, check := range checks {
		out = append(out, check(compatBin))
	}
	return MigrateRuntimeRun{Results: out, AtlasVersion: atlasVersion, AtlasBinary: atlasBin}
}

func configuredMigrateRuntimeTargets(getenv func(string) string) []migrateRuntimeTarget {
	targets := []struct{ label, env string }{
		{"postgres", "CONFORMANCE_POSTGRES_URL"},
		{"mysql", "CONFORMANCE_MYSQL_URL"},
		{"mariadb", "CONFORMANCE_MARIADB_URL"},
	}
	configured := make([]migrateRuntimeTarget, 0, len(targets))
	for _, target := range targets {
		if url := getenv(target.env); url != "" {
			configured = append(configured, migrateRuntimeTarget{Label: target.label, URL: url})
		}
	}
	return configured
}

func sqliteMigrateApplyRecordsState(bin string) Result {
	const fixture = "sqlite/apply-state"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": "CREATE TABLE pets (id INTEGER PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "apply.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--revisions-schema", "main",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	if detail := compareSQLiteTables(db, []string{"atlas_schema_revisions", "pets", "users"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
		{Version: "2", Description: "second", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}

	status, err := commandOutput(bin, []string{
		"migrate", "status",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--revisions-schema", "main",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "status", status, err)
	}
	if detail := compareMigrateRuntimeStatus(status, "2", 2, 0); detail != "" {
		return migrateRuntimeGap(fixture, "status", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"apply created expected SQLite tables, Atlas revision rows, and applied status", ""}
}

func sqliteMigrateSetRepairsRevisionState(bin string) Result {
	const fixture = "sqlite/set-repair-state"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": "CREATE TABLE pets (id INTEGER PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "set.db")
	output, err := commandOutput(bin, []string{
		"migrate", "set", "1",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--revisions-schema", "main",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "set", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 0, Total: 0, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}

	output, err = commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--revisions-schema", "main",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}
	if detail := compareSQLiteTables(db, []string{"atlas_schema_revisions", "pets"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 0, Total: 0, OperatorVersion: "Ptah"},
		{Version: "2", Description: "second", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"set recorded repair state and apply executed only the remaining migration", ""}
}

func sqliteMigrateApplyTxModeAllRollsBack(bin string) Result {
	return sqliteMigrateApplyTxMode(bin, "sqlite/tx-mode-all", "all", []string{"atlas_schema_revisions"})
}

func sqliteMigrateApplyTxModeFileKeepsPriorFiles(bin string) Result {
	return sqliteMigrateApplyTxMode(bin, "sqlite/tx-mode-file", "file", []string{"atlas_schema_revisions", "pets", "users"})
}

func sqliteMigrateApplyTxModeNoneKeepsPartialStatement(bin string) Result {
	return sqliteMigrateApplyTxMode(bin, "sqlite/tx-mode-none", "none", []string{"atlas_schema_revisions", "broken", "pets", "users"})
}

func sqliteMigrateApplyTxMode(bin, fixture, mode string, wantTables []string) Result {
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": "CREATE TABLE pets (id INTEGER PRIMARY KEY);\n",
		"3_third.sql":  "CREATE TABLE broken (id INTEGER);\nTHIS IS A FAILING STATEMENT;\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, mode+".db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--tx-mode", mode,
	})
	if err == nil {
		return migrateRuntimeGap(fixture, "apply", "broken migration unexpectedly succeeded")
	}
	if !strings.Contains(output, "THIS IS A FAILING STATEMENT") {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	if detail := compareSQLiteTables(db, wantTables); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"`--tx-mode " + mode + "` leaves the expected SQLite state after a failed migration", ""}
}

// migrateRuntimeStatusFacts holds the three numbers both binaries report from
// `migrate status`, parsed out of whichever vocabulary the binary uses.
type migrateRuntimeStatusFacts struct {
	Current string
	Applied int
	Pending int
}

// parseMigrateRuntimeStatus reads status facts from either spelling.
//
// Older Ptah builds printed "Current Version:", "Applied Migrations:" and
// "Pending Migrations:"; the pinned Atlas CE and current ptah-compat surface
// print "-- Current Version:", "-- Executed Files:" and "-- Pending Files:".
// The probe accepts both vocabularies and compares their parsed values so it
// measures status semantics rather than alignment whitespace.
//
// Parsing also makes the comparison exact. `strings.Contains(status,
// "Current Version: 2")` is satisfied by "Current Version: 20260801000002" —
// the pre-fix output recorded in stokaro/ptah#957 — so a substring check cannot
// tell the fix from the bug it pins.
func parseMigrateRuntimeStatus(output string) (migrateRuntimeStatusFacts, string) {
	facts := migrateRuntimeStatusFacts{Applied: -1, Pending: -1}
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimSpace(strings.TrimPrefix(line, "--"))
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "Current Version":
			facts.Current = value
		case "Applied Migrations", "Executed Files":
			parsed, err := strconv.Atoi(value)
			if err != nil {
				return facts, fmt.Sprintf("unparsable applied count %q", value)
			}
			facts.Applied = parsed
		case "Pending Migrations", "Pending Files":
			parsed, err := strconv.Atoi(value)
			if err != nil {
				return facts, fmt.Sprintf("unparsable pending count %q", value)
			}
			facts.Pending = parsed
		}
	}
	if facts.Current == "" || facts.Applied < 0 || facts.Pending < 0 {
		return facts, "status output did not carry current/applied/pending facts in either vocabulary: " + oneLine(output)
	}
	return facts, ""
}

// compareMigrateRuntimeStatus checks parsed status facts against expectations.
func compareMigrateRuntimeStatus(output, wantCurrent string, wantApplied, wantPending int) string {
	facts, detail := parseMigrateRuntimeStatus(output)
	if detail != "" {
		return detail
	}
	if facts.Current != wantCurrent || facts.Applied != wantApplied || facts.Pending != wantPending {
		return fmt.Sprintf("status = current %q, applied %d, pending %d; want current %q, applied %d, pending %d",
			facts.Current, facts.Applied, facts.Pending, wantCurrent, wantApplied, wantPending)
	}
	return ""
}

// sqliteMigrateApplyTxtarChecksGate proves an Atlas txtar checks.sql section is
// enforced as a pre-migration gate on the compat surface (stokaro/ptah#956): a
// failing assertion must abort the apply with exit 1 before any migration.sql
// statement runs, and must record nothing, so the retry after fixing the data
// works with no flags.
//
// Those are the Atlas-observable facts. Atlas prints
// `Error: check assertion "..." returned false`, so Ptah's
// "checks.sql#N ... was not satisfied" wording is NOT Atlas parity; the token
// assertion below is a Ptah self-consistency pin that the abort names the
// failing check. Atlas CE, by contrast, executes the section as plain SQL and
// applies anyway.
func sqliteMigrateApplyTxtarChecksGate(bin string) Result {
	const fixture = "sqlite/txtar-checks-gate"
	const issue = "stokaro/ptah#956"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY);\nINSERT INTO users (id) VALUES (1);\n",
		// The assertion text matches the one recorded in stokaro/ptah#956.
		"2_second.sql": "-- atlas:txtar\n\n" +
			"-- checks.sql --\n" +
			"SELECT NOT EXISTS (SELECT 1 FROM users);\n\n" +
			"-- migration.sql --\n" +
			"ALTER TABLE users ADD COLUMN email TEXT;\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "checks.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err == nil {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			"failing txtar checks.sql unexpectedly applied: " + oneLine(output), issue}
	}
	if detail := compareProcessExitCode(err, 1); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			detail + ": " + oneLine(output), issue}
	}
	// Ptah self-consistency, not Atlas wording: see the function comment.
	if !strings.Contains(output, "checks.sql#1") || !strings.Contains(output, "was not satisfied") {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			"Ptah's abort did not name the failing checks.sql assertion: " + oneLine(output), issue}
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	var emailColumns int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'email'`).Scan(&emailColumns); err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	if emailColumns != 0 {
		return Result{migrateRuntimeProbeName, fixture, "inspect", Gap,
			"migration.sql body ran despite the failing checks.sql gate: users.email exists", issue}
	}
	// The blocked migration must leave no revision row at all: checks run before
	// any bookkeeping write, so the apply is recorded as never started. Atlas
	// behaves the same way, and it is what lets the retry below work with no
	// flags. The compat surface does register --allow-dirty, but that flag
	// cannot clear a dirty row: the retry fails on the revision re-insert with
	// a UNIQUE violation (stokaro/ptah#966), so a recorded failure here would
	// leave no working in-band recovery.
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 2, Total: 2, OperatorVersion: "Ptah"},
	}); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "revisions", Gap, detail, issue}
	}

	// Recovery half: once the guarded data is fixed, the retry succeeds with no
	// flags and no revision repair.
	if _, err := db.ExecContext(context.Background(), "DELETE FROM users"); err != nil {
		return migrateRuntimeFail(fixture, "fix-data", err)
	}
	retry, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return Result{migrateRuntimeProbeName, fixture, "retry", Gap,
			"retry after fixing the checked data did not apply: " + oneLine(retry), issue}
	}
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'email'`).Scan(&emailColumns); err != nil {
		return migrateRuntimeFail(fixture, "retry", err)
	}
	if emailColumns != 1 {
		return Result{migrateRuntimeProbeName, fixture, "retry", Gap,
			"retry reported success but did not add users.email", issue}
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"failing txtar checks.sql aborted the apply before the body (exit 1, names checks.sql#1, no schema change, no revision row) and the retry after fixing the data succeeded", ""}
}

// sqliteMigrateApplyTxtarChecksErrorGate covers the other branch of the check
// engine: an assertion that cannot RUN, rather than one that runs and returns
// false. It fails closed with a different message ("could not run"), which the
// falsy-assertion probe's tokens would not match, and it must block the body
// and record nothing just the same (stokaro/ptah#956).
func sqliteMigrateApplyTxtarChecksErrorGate(bin string) Result {
	const fixture = "sqlite/txtar-checks-error-gate"
	const issue = "stokaro/ptah#956"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		// The assertion references a table that does not exist, so the query
		// itself errors instead of returning a falsy scalar.
		"2_second.sql": "-- atlas:txtar\n\n" +
			"-- checks.sql --\n" +
			"SELECT NOT EXISTS (SELECT 1 FROM table_that_does_not_exist);\n\n" +
			"-- migration.sql --\n" +
			"ALTER TABLE users ADD COLUMN email TEXT;\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "checks-error.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err == nil {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			"an erroring checks.sql assertion did not block the migration: " + oneLine(output), issue}
	}
	if detail := compareProcessExitCode(err, 1); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			detail + ": " + oneLine(output), issue}
	}
	// Ptah self-consistency, not Atlas wording: the erroring branch must be
	// distinguishable from the falsy branch, which says "was not satisfied".
	if !strings.Contains(output, "could not run") {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			"an erroring assertion did not report that the check could not run: " + oneLine(output), issue}
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	var emailColumns int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'email'`).Scan(&emailColumns); err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	if emailColumns != 0 {
		return Result{migrateRuntimeProbeName, fixture, "inspect", Gap,
			"migration.sql body ran despite the erroring checks.sql gate: users.email exists", issue}
	}
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "revisions", Gap, detail, issue}
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"an erroring checks.sql assertion failed closed: exit 1, the body did not run, and no revision row was recorded", ""}
}

func sqliteMigrateApplyTxtarNamedChecksOneOf(bin string) Result {
	const fixture = "sqlite/txtar-named-checks-oneof"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": `-- atlas:txtar

-- checks/base.sql --
SELECT 1;

-- checks/alternatives.sql --
-- atlas:assert oneof
SELECT 0;
SELECT 1;

-- migration.sql --
ALTER TABLE users ADD COLUMN email TEXT;
`,
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "named-oneof.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	var emailColumns int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'email'`).Scan(&emailColumns); err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	if emailColumns != 1 {
		return migrateRuntimeGap(fixture, "inspect", "named checks passed but migration.sql did not add users.email")
	}
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
		{Version: "2", Description: "second", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"ordered checks/*.sql sections ran before migration.sql and the oneof group passed when one of two assertions succeeded", ""}
}

type sqliteTxtarCheckFailureScenario struct {
	fixture     string
	checks      string
	outputParts []string
	detail      string
}

func sqliteMigrateApplyTxtarNamedChecksArchiveOrder(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-named-checks-archive-order",
		checks: `-- checks/first.sql --
SELECT 0;

-- checks/second.sql --
SELECT NULL;
`,
		outputParts: []string{"checks/first.sql#1", "was not satisfied"},
		detail:      "named check files ran in archive order and the first failure blocked migration.sql without recording the migration",
	})
}

func sqliteMigrateApplyTxtarOneOfFailure(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-oneof-all-false",
		checks: `-- checks/alternatives.sql --
-- atlas:assert oneof
SELECT 0;
SELECT NULL;
`,
		outputParts: []string{"checks/alternatives.sql", "none of 2 assertions passed"},
		detail:      "a oneof group with no successful assertion failed closed before migration.sql and wrote no revision row",
	})
}

func sqliteMigrateApplyTxtarEmptyOneOfFailure(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-oneof-empty",
		checks: `-- checks/empty.sql --
-- atlas:assert oneof
`,
		outputParts: []string{"checks/empty.sql", "none of 0 assertions passed"},
		detail:      "an empty oneof group failed closed before migration.sql and wrote no revision row",
	})
}

func sqliteMigrateApplyTxtarMultiRowFailure(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-check-multiple-rows",
		checks: `-- checks/cardinality.sql --
SELECT 1 UNION ALL SELECT 1;
`,
		outputParts: []string{"exactly one row", "got more than 1"},
		detail:      "a multi-row assertion failed closed before migration.sql and wrote no revision row",
	})
}

func sqliteMigrateApplyTxtarMultiColumnFailure(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-check-multiple-columns",
		checks: `-- checks/cardinality.sql --
SELECT 1, 1;
`,
		outputParts: []string{"exactly one column", "got 2"},
		detail:      "a multi-column assertion failed closed before migration.sql and wrote no revision row",
	})
}

func sqliteMigrateApplyTxtarZeroRowFailure(bin string) Result {
	return runSQLiteTxtarCheckFailure(bin, sqliteTxtarCheckFailureScenario{
		fixture: "sqlite/txtar-check-zero-rows",
		checks: `-- checks/cardinality.sql --
SELECT 1 WHERE 0;
`,
		outputParts: []string{"exactly one row", "got 0"},
		detail:      "a zero-row assertion failed closed before migration.sql and wrote no revision row",
	})
}

func runSQLiteTxtarCheckFailure(bin string, scenario sqliteTxtarCheckFailureScenario) Result {
	const issue = "stokaro/ptah#964"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": "-- atlas:txtar\n\n" + scenario.checks +
			"\n-- migration.sql --\nALTER TABLE users ADD COLUMN email TEXT;\n",
	})
	if err != nil {
		return migrateRuntimeFail(scenario.fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, scenario.fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "checks.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err == nil {
		return Result{migrateRuntimeProbeName, scenario.fixture, "apply", Gap,
			"invalid txtar check unexpectedly applied: " + oneLine(output), issue}
	}
	if detail := compareProcessExitCode(err, 1); detail != "" {
		return Result{migrateRuntimeProbeName, scenario.fixture, "apply", Gap,
			detail + ": " + oneLine(output), issue}
	}
	for _, part := range scenario.outputParts {
		if !strings.Contains(output, part) {
			return Result{migrateRuntimeProbeName, scenario.fixture, "diagnostic", Gap,
				fmt.Sprintf("apply output did not contain %q: %s", part, oneLine(output)), issue}
		}
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(scenario.fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	var emailColumns int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM pragma_table_info('users') WHERE name = 'email'`).Scan(&emailColumns); err != nil {
		return migrateRuntimeFail(scenario.fixture, "inspect", err)
	}
	if emailColumns != 0 {
		return Result{migrateRuntimeProbeName, scenario.fixture, "inspect", Gap,
			"migration.sql body ran despite the invalid txtar check", issue}
	}
	if detail := compareSQLiteRevisions(db, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return Result{migrateRuntimeProbeName, scenario.fixture, "revisions", Gap, detail, issue}
	}
	return Result{migrateRuntimeProbeName, scenario.fixture, "inspect", OK, scenario.detail, ""}
}

// migrateRuntimeFailingDownStatement is the deliberately invalid statement in
// the failed-down fixture's down.sql. Ptah echoes the failing statement in its
// error, so seeing it is proof the down body actually executed rather than the
// run failing earlier for an unrelated reason.
const migrateRuntimeFailingDownStatement = "THIS IS A FAILING STATEMENT"

// sqliteMigrateDownFailureRecordsRepairState pins Ptah's intentional safety
// divergence for Atlas-shaped failed-down bookkeeping (stokaro/ptah#957).
// Atlas hides the failed rollback behind an applied row; Ptah records a dirty
// down row so status and repair can recover it without losing evidence.
//
// The database also carries an Atlas Pro `.atlas_cloud_identifier` row, which
// is the shape a real Pro user's database has when this happens: Pro writes
// that row on `migrate down`, so a failed down and a dot row co-occur.
func sqliteMigrateDownFailureRecordsRepairState(bin string) Result {
	const fixture = "sqlite/down-failure-revisions"
	const issue = "stokaro/ptah#957"
	const firstMigration = "CREATE TABLE users (id INTEGER PRIMARY KEY);\n"
	const secondMigration = "-- atlas:txtar\n\n" +
		"-- migration.sql --\n" +
		"CREATE TABLE pets (id INTEGER PRIMARY KEY);\n\n" +
		"-- down.sql --\n" +
		"DROP TABLE pets;\n" +
		migrateRuntimeFailingDownStatement + ";\n"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  firstMigration,
		"2_second.sql": secondMigration,
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "down.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	if err := seedAtlasCloudIdentifierRow(db, "d66dcf67-8da4-4996-8157-926c77d073be"); err != nil {
		return migrateRuntimeFail(fixture, "seed-metadata-row", err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO pets (id) VALUES (42)`); err != nil {
		return migrateRuntimeFail(fixture, "seed-user-row", err)
	}
	before, err := projectConfigRevisionMetadataFacts(db)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}

	downStartedAt := time.Now()
	down, err := commandOutput(bin, []string{
		"migrate", "down",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--to-version", "1",
	})
	downFinishedAt := time.Now()
	if err == nil {
		return Result{migrateRuntimeProbeName, fixture, "down", Gap,
			"the broken down migration unexpectedly succeeded: " + oneLine(down), issue}
	}
	// Liveness guards. Several unrelated failures also exit 1 while writing
	// nothing, which would make every assertion below trivially true:
	//   - a down.sql section that is missing entirely, which fails with
	//     "no Atlas down migration" before any statement runs.
	// "Rolling back migration" is logged before the body executes, so it is not
	// enough on its own; the down body is only proven to have run by the failing
	// statement appearing in the error.
	if strings.Contains(down, "no Atlas down migration") {
		return migrateRuntimeFail(fixture, "down",
			fmt.Errorf("the fixture lost its down.sql section, so no down body ran: %s", oneLine(down)))
	}
	if !strings.Contains(down, migrateRuntimeFailingDownStatement) {
		return migrateRuntimeFail(fixture, "down",
			fmt.Errorf("the down body did not run to its failing statement, so nothing was measured: %s", oneLine(down)))
	}
	if detail := compareProcessExitCode(err, 1); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "down", Gap,
			detail + ": " + oneLine(down), issue}
	}

	after, err := projectConfigRevisionMetadataFacts(db)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	if err := validateFailedDownRevisionTransition(before, after, failedDownRevisionExpectation{
		version:             "2",
		baselineDescription: "second",
		baselineTotal:       1,
		baselineHash: atlasMetadataChainedEntryHash(
			atlasMetadataHashInput{name: "1_first.sql", contents: []byte(firstMigration)},
			atlasMetadataHashInput{name: "2_second.sql", contents: []byte(secondMigration)},
		),
		applied:        0,
		total:          2,
		errorFragment:  "syntax error",
		errorStatement: migrateRuntimeFailingDownStatement + ";",
		window: projectConfigApplyWindow{
			startedAt:  downStartedAt,
			finishedAt: downFinishedAt,
		},
	}); err != nil {
		return Result{migrateRuntimeProbeName, fixture, "revisions", Gap,
			err.Error(), issue}
	}
	if err := validateFailedDownPetsState(db); err != nil {
		return Result{migrateRuntimeProbeName, fixture, "database", Gap,
			err.Error(), issue}
	}

	status, err := commandOutput(bin, []string{
		"migrate", "status",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "status", status, err)
	}
	for _, fragment := range []string{
		"Migration Status: PENDING",
		"-- Current Version: 2 (0 statements applied)",
		"-- Next Version:    2 (2 statements left)",
		"-- Executed Files:  2 (last one partially)",
		"-- Pending Files:   1",
		"Last migration attempt had errors:",
		"-- SQL:   " + migrateRuntimeFailingDownStatement + ";",
	} {
		if !strings.Contains(status, fragment) {
			return Result{migrateRuntimeProbeName, fixture, "status", Gap,
				fmt.Sprintf("failed-down status is missing %q: %s", fragment, oneLine(status)), issue}
		}
	}
	if !strings.Contains(status, "-- ERROR: ") {
		return Result{migrateRuntimeProbeName, fixture, "status", Gap,
			"failed-down status omitted the stored error: " + oneLine(status), issue}
	}
	return Result{migrateRuntimeProbeName, fixture, "ptah-better", OK,
		"unlike Atlas's measured hidden failed-down state, Ptah rolled back the preceding DROP TABLE, preserved the pets sentinel row and every Pro metadata row, and marked version 2 as a dirty down with 0/2 progress, the failing statement, timing, and operator direction; status exposed the partial rollback for repair", issue}
}

func validateFailedDownPetsState(db *sql.DB) error {
	var count, minimumID, maximumID int
	err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*), MIN(id), MAX(id) FROM pets`,
	).Scan(&count, &minimumID, &maximumID)
	if err != nil {
		return fmt.Errorf("inspect pets after failed down: %w", err)
	}
	if count != 1 || minimumID != 42 || maximumID != 42 {
		return fmt.Errorf("pets rows after failed down = count %d, min id %d, max id %d; want the sole sentinel id 42", count, minimumID, maximumID)
	}
	return nil
}

// seedAtlasCloudIdentifierRow inserts the measured Atlas Pro metadata row:
// UUID description, applied=0, total=0, empty hash, NULL error/error_stmt and
// partial_hashes. Pro writes one of these on `migrate down` even in purely
// local mode.
func seedAtlasCloudIdentifierRow(db *sql.DB, identifier string) error {
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO atlas_schema_revisions
(version, description, type, applied, total, executed_at, execution_time, error, error_stmt, hash, partial_hashes, operator_version)
VALUES (?, ?, 2, 0, 0, '2026-08-01 12:04:21.291103+02:00', 0, NULL, NULL, '', NULL, 'Atlas CLI Atlas')`,
		"."+identifierSuffix(identifier), identifier)
	return err
}

// identifierSuffix keeps the seeded versions distinct while all starting with
// the dot that marks them as metadata. The first one keeps Atlas's own
// `.atlas_cloud_identifier` name.
func identifierSuffix(identifier string) string {
	if identifier == "d66dcf67-8da4-4996-8157-926c77d073be" || identifier == "472fecf4-5a9c-431f-8ff1-8e1facd1d50b" {
		return "atlas_cloud_identifier"
	}
	return "atlas_" + identifier
}

// sqliteMigrateStatusToleratesRevisionMetadataRow proves the dot-prefixed
// metadata row Atlas Pro `migrate down` writes (`.atlas_cloud_identifier`,
// inserted even in purely local mode) does not break Ptah's revision readers
// (stokaro/ptah#957): status stays clean, version math skips the row, and the
// row survives byte-identically.
func sqliteMigrateStatusToleratesRevisionMetadataRow(bin string) Result {
	const fixture = "sqlite/revision-metadata-row"
	const issue = "stokaro/ptah#957"
	root, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  "CREATE TABLE users (id INTEGER PRIMARY KEY);\n",
		"2_second.sql": "CREATE TABLE pets (id INTEGER PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}

	dbPath := filepath.Join(root, "metadata.db")
	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	db, err := openSQLiteRuntimeDB(dbPath)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = db.Close() }()
	// Two dot rows, not one: the readers must skip every metadata row, and a
	// single-row probe cannot tell "skips dot rows" from "skips one dot row".
	if err := seedAtlasCloudIdentifierRow(db, "472fecf4-5a9c-431f-8ff1-8e1facd1d50b"); err != nil {
		return migrateRuntimeFail(fixture, "seed-metadata-row", err)
	}
	if err := seedAtlasCloudIdentifierRow(db, "9b1c0f52-2f77-4a1e-9a0e-2f2f1b7c4d10"); err != nil {
		return migrateRuntimeFail(fixture, "seed-metadata-row", err)
	}
	rowsBefore, err := sqliteMetadataRowLiterals(db)
	if err != nil {
		return migrateRuntimeFail(fixture, "seed-metadata-row", err)
	}
	if len(rowsBefore) != 2 {
		return migrateRuntimeFail(fixture, "seed-metadata-row",
			fmt.Errorf("seeded metadata rows = %d, want 2", len(rowsBefore)))
	}

	status, err := commandOutput(bin, []string{
		"migrate", "status",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return Result{migrateRuntimeProbeName, fixture, "status", Gap,
			"status aborted on the metadata rows: " + oneLine(status), issue}
	}
	if detail := compareMigrateRuntimeStatus(status, "2", 2, 0); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "status", Gap,
			"status math did not skip the metadata rows: " + detail, issue}
	}

	// The write path stokaro/ptah#957 explicitly asks about: `migrate set`
	// deletes revisions above its target, and must not take the dot rows with
	// them.
	set, err := commandOutput(bin, []string{
		"migrate", "set", "1",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return Result{migrateRuntimeProbeName, fixture, "set", Gap,
			"migrate set aborted with metadata rows present: " + oneLine(set), issue}
	}
	setStatus, err := commandOutput(bin, []string{
		"migrate", "status",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "set", setStatus, err)
	}
	if detail := compareMigrateRuntimeStatus(setStatus, "1", 1, 1); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "set", Gap,
			"after migrate set 1, " + detail, issue}
	}

	// `migrate set` rewinds revision history only; the objects migration 2
	// created are still there. Drop the table so replaying it is meaningful,
	// which is also what an operator rewinding history by hand would do.
	if _, err := db.ExecContext(context.Background(), "DROP TABLE pets"); err != nil {
		return migrateRuntimeFail(fixture, "reapply", err)
	}

	// Re-apply the remainder without a migration transaction, so the dot rows
	// are also exercised against the non-transactional write path.
	reapply, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", sqliteURL(dbPath),
		"--dir", fileURL(migrations),
		"--tx-mode", "none",
	})
	if err != nil {
		return Result{migrateRuntimeProbeName, fixture, "reapply", Gap,
			"tx-mode none apply aborted with metadata rows present: " + oneLine(reapply), issue}
	}

	rowsAfter, err := sqliteMetadataRowLiterals(db)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	if !slices.Equal(rowsBefore, rowsAfter) {
		return Result{migrateRuntimeProbeName, fixture, "inspect", Gap,
			fmt.Sprintf("metadata rows changed: before %v, after %v", rowsBefore, rowsAfter), issue}
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"status, migrate set and a tx-mode none apply all skip two `.atlas_cloud_identifier` metadata rows in their version math, and both rows survive byte-identically", ""}
}

// sqliteMetadataRowLiterals renders every dot-prefixed metadata row as one
// quote()-rendered tuple over all 12 columns, so survival comparisons are
// byte-precise including NULL versus the empty string.
//
// It returns a slice rather than scanning a single row: a write path that
// deleted the rows then shows up as a shorter slice — a legible gap naming
// what changed — instead of sql.ErrNoRows, which the harness would report as
// an opaque `fail`. Returning all of them also stops a second metadata row
// from being silently ignored.
func sqliteMetadataRowLiterals(db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(context.Background(),
		`SELECT quote(version) || '|' || quote(description) || '|' || quote(type) || '|' ||
quote(applied) || '|' || quote(total) || '|' || quote(executed_at) || '|' ||
quote(execution_time) || '|' || quote(error) || '|' || quote(error_stmt) || '|' ||
quote(hash) || '|' || quote(partial_hashes) || '|' || quote(operator_version)
FROM atlas_schema_revisions WHERE version LIKE '.%' ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var literals []string
	for rows.Next() {
		var literal string
		if err := rows.Scan(&literal); err != nil {
			return nil, err
		}
		literals = append(literals, literal)
	}
	return literals, rows.Err()
}

func postgresMigrateApplyCustomRevisionsSchema(bin, dbURL string) Result {
	const fixture = "postgres/custom-revisions-schema"
	schema := migrateRuntimeIdentifier("ptah_rt_pg_schema")
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE " + quotePostgresIdentifier(schema) + ".users (id integer PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := cleanupPostgresRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", dbURL,
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := comparePostgresRelations(conn, schema, []string{"atlas_schema_revisions", "users"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := comparePostgresRevisions(conn, schema, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"apply created expected PostgreSQL schema objects and Atlas revision rows in a custom revisions schema", ""}
}

func postgresMigrateNoTransactionConcurrentIndex(bin, atlasBin, dbURL string) Result {
	const fixture = "postgres/no-transaction-concurrent-index"
	atlasSchema := migrateRuntimeIdentifier("ptah_rt_pg_notx_atlas")
	ptahSchema := migrateRuntimeIdentifier("ptah_rt_pg_notx_ptah")

	atlasMigrations, cleanupAtlas, err := postgresNoTransactionMigrations(atlasSchema)
	if err != nil {
		return migrateRuntimeFail(fixture, "atlas-setup", err)
	}
	defer cleanupAtlas()
	ptahMigrations, cleanupPtah, err := postgresNoTransactionMigrations(ptahSchema)
	if err != nil {
		return migrateRuntimeFail(fixture, "ptah-setup", err)
	}
	defer cleanupPtah()

	if result := migrateRuntimeHash(atlasBin, atlasMigrations, fixture); result != nil {
		result.Stage = "atlas-hash"
		return *result
	}
	if result := migrateRuntimeHash(bin, ptahMigrations, fixture); result != nil {
		result.Stage = "ptah-hash"
		return *result
	}
	if result := cleanupPostgresRuntimeSchema(dbURL, atlasSchema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, atlasSchema, fixture) //nolint:errcheck
	if result := cleanupPostgresRuntimeSchema(dbURL, ptahSchema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, ptahSchema, fixture) //nolint:errcheck

	atlasOutput, atlasErr := commandOutput(atlasBin, []string{
		"migrate", "apply",
		"--url", dbURL,
		"--dir", fileURL(atlasMigrations),
		"--revisions-schema", atlasSchema,
		"--tx-mode", "file",
		"--allow-dirty",
	})
	if atlasErr == nil {
		return fileTxModeGapForIssue(
			fixture,
			"atlas-apply",
			"Atlas CE unexpectedly honored the no-separator txmode directive on PostgreSQL: "+oneLine(atlasOutput),
			fileTxModeNoSeparatorIssue,
		)
	}
	if detail := compareProcessExitCode(atlasErr, 1); detail != "" {
		return fileTxModeGapForIssue(
			fixture,
			"atlas-apply",
			detail+": "+oneLine(atlasOutput),
			fileTxModeNoSeparatorIssue,
		)
	}
	if !strings.Contains(atlasOutput, "CREATE INDEX CONCURRENTLY cannot run inside a transaction block") {
		return fileTxModeGapForIssue(
			fixture,
			"atlas-apply",
			"Atlas CE failed for an unexpected reason: "+oneLine(atlasOutput),
			fileTxModeNoSeparatorIssue,
		)
	}

	atlasConn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "atlas-inspect", err)
	}
	defer func() { _ = atlasConn.Close() }()
	if detail := comparePostgresIndexes(atlasConn, atlasSchema, "users", []string{"users_pkey"}); detail != "" {
		return fileTxModeGapForIssue(fixture, "atlas-inspect", detail, fileTxModeNoSeparatorIssue)
	}
	atlasOperator, err := pinnedAtlasOperatorVersion()
	if err != nil {
		return migrateRuntimeFail(fixture, "atlas-revisions", err)
	}
	if detail := comparePostgresRevisions(atlasConn, atlasSchema, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: atlasOperator},
	}); detail != "" {
		return fileTxModeGapForIssue(fixture, "atlas-revisions", detail, fileTxModeNoSeparatorIssue)
	}

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", dbURL,
		"--dir", fileURL(ptahMigrations),
		"--revisions-schema", ptahSchema,
		"--tx-mode", "file",
		"--allow-dirty",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "ptah-apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "ptah-inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := comparePostgresIndexes(conn, ptahSchema, "users", []string{"users_email_idx", "users_pkey"}); detail != "" {
		return fileTxModeGapForIssue(fixture, "ptah-inspect", detail, fileTxModeNoSeparatorIssue)
	}
	if detail := comparePostgresRevisions(conn, ptahSchema, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
		{Version: "2", Description: "index", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return fileTxModeGapForIssue(fixture, "ptah-revisions", detail, fileTxModeNoSeparatorIssue)
	}
	return Result{migrateRuntimeProbeName, fixture, fileTxModePtahBetterStage, OK,
		"on live PostgreSQL, Atlas CE dropped `-- atlas:txmode none` directly above CREATE INDEX CONCURRENTLY, failed, and left one revision with no concurrent index; Ptah honored the directive, created the index outside a transaction, and recorded both revisions",
		"stokaro/ptah#1081"}
}

func postgresNoTransactionMigrations(schema string) (string, func(), error) {
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql": "CREATE TABLE " + quotePostgresIdentifier(schema) + ".users (id integer PRIMARY KEY, email text);\n",
		"2_index.sql": "-- atlas:txmode none\n" +
			"CREATE INDEX CONCURRENTLY users_email_idx ON " + quotePostgresIdentifier(schema) + ".users (email);\n",
	})
	return migrations, cleanup, err
}

func postgresMigrateTxtarCheckEscapeString(bin, dbURL string) Result {
	const fixture = "postgres/txtar-check-escape-string"
	schema := migrateRuntimeIdentifier("ptah_rt_pg_check_escape")
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_escape.sql": "-- atlas:txtar\n\n" +
			"-- checks/escape.sql --\n" +
			"SELECT E'it\\'s; one literal' = E'it\\'s; one literal';\n\n" +
			"-- migration.sql --\n" +
			"CREATE TABLE " + quotePostgresIdentifier(schema) + ".escape_ok (id integer PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := cleanupPostgresRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", dbURL,
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := comparePostgresRelations(conn, schema, []string{"atlas_schema_revisions", "escape_ok"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := comparePostgresRevisions(conn, schema, []sqliteRevisionFact{
		{Version: "1", Description: "escape", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"PostgreSQL E-string semicolons remained inside one assertion and the guarded migration applied", ""}
}

func postgresMigrateTxtarCheckSessionIsolation(bin, dbURL string) Result {
	const fixture = "postgres/txtar-check-session-isolation"
	schema := migrateRuntimeIdentifier("ptah_rt_pg_check_session")
	lockID := time.Now().UnixNano()
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_lock.sql": "-- atlas:txtar\n\n" +
			"-- checks/session.sql --\n" +
			fmt.Sprintf("SELECT pg_try_advisory_lock(%d);\n\n", lockID) +
			"-- migration.sql --\n" +
			"CREATE TABLE " + quotePostgresIdentifier(schema) + ".lock_ok (id integer PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := cleanupPostgresRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", dbURL,
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := comparePostgresRelations(conn, schema, []string{"atlas_schema_revisions", "lock_ok"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := comparePostgresRevisions(conn, schema, []sqliteRevisionFact{
		{Version: "1", Description: "lock", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	var acquired bool
	if err := conn.QueryRowContext(context.Background(), "SELECT pg_try_advisory_lock($1)", lockID).Scan(&acquired); err != nil {
		return migrateRuntimeFail(fixture, "inspect-lock", err)
	}
	if !acquired {
		return Result{migrateRuntimeProbeName, fixture, "inspect-lock", Gap,
			"the pre-migration check leaked its PostgreSQL advisory lock into a live session", "stokaro/ptah#964"}
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"the check ran on a disposable PostgreSQL session: migration.sql applied and its advisory lock was available afterward", ""}
}

// postgresGenerateDiffSkipDropTable exercises the ptah.yaml diff policy end to
// end: given a database that still has a table the desired schema drops, plus a
// `diff.skip: [drop_table]` policy, `ptah migrations generate` must omit the
// DROP TABLE statement, record the omission as a comment, and still emit the
// non-skipped change (an added column). This is Atlas-OSS diff-policy parity
// (stokaro/ptah#668).
func postgresGenerateDiffSkipDropTable(bin, dbURL string) Result {
	const fixture = "postgres/generate-diff-skip-drop-table"
	schema := migrateRuntimeIdentifier("ptah_rt_pg_diffskip")

	if result := cleanupPostgresRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupPostgresRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck
	if result := seedPostgresDiffSkipSchema(dbURL, schema, fixture); result != nil {
		return *result
	}

	root, cleanup, err := diffSkipWorkdir(schema)
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()

	output, err := commandOutput(bin, []string{
		"migrations", "generate",
		"--config", filepath.Join(root, "ptah.yaml"),
		"--root-dir", filepath.Join(root, "models"),
		"--db-url", dbURL,
		"--migrations-dir", filepath.Join(root, "out"),
		"--schemas", schema,
		"--name", "diffskip",
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "generate", output, err)
	}

	up, err := readGeneratedUpSQL(filepath.Join(root, "out"))
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	// The DROP TABLE statement always carries IF EXISTS; the omission comment
	// mentions "DROP TABLE" too, so match the statement form specifically.
	if strings.Contains(up, "DROP TABLE IF EXISTS") {
		return migrateRuntimeGap(fixture, "generate", "skipped DROP TABLE was still emitted: "+oneLine(up))
	}
	if !strings.Contains(up, "omitted by diff policy") {
		return migrateRuntimeGap(fixture, "generate", "skip omission comment was not emitted: "+oneLine(up))
	}
	if !strings.Contains(up, "ADD COLUMN") {
		return migrateRuntimeGap(fixture, "generate", "non-skipped ADD COLUMN change was not emitted: "+oneLine(up))
	}
	return Result{migrateRuntimeProbeName, fixture, "generate", OK,
		"`diff.skip: [drop_table]` omitted the DROP TABLE, recorded the omission comment, and kept the ADD COLUMN change", ""}
}

func seedPostgresDiffSkipSchema(dbURL, schema, fixture string) *Result {
	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		result := migrateRuntimeFail(fixture, "seed", err)
		return &result
	}
	defer func() { _ = conn.Close() }()
	stmts := []string{
		"CREATE SCHEMA " + quotePostgresIdentifier(schema),
		"CREATE TABLE " + quotePostgresIdentifier(schema) + ".legacy (id integer PRIMARY KEY)",
		"CREATE TABLE " + quotePostgresIdentifier(schema) + ".keep (id integer PRIMARY KEY)",
	}
	for _, stmt := range stmts {
		if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
			result := migrateRuntimeFail(fixture, "seed", err)
			return &result
		}
	}
	return nil
}

// diffSkipWorkdir writes a Go entity describing the desired schema (the kept
// table gains a note column; the legacy table is absent) and a ptah.yaml that
// skips table drops.
func diffSkipWorkdir(schema string) (string, func(), error) {
	root, err := os.MkdirTemp("", "diff-skip-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	models := filepath.Join(root, "models")
	if err := os.MkdirAll(filepath.Join(root, "out"), 0o755); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := os.MkdirAll(models, 0o755); err != nil {
		cleanup()
		return "", nil, err
	}
	model := "package models\n\n" +
		"//ptah:schema:table name=\"keep\" schema=\"" + schema + "\"\n" +
		"type Keep struct {\n" +
		"\t//ptah:schema:field name=\"id\" type=\"INTEGER\" primary=\"true\"\n" +
		"\tID int\n" +
		"\t//ptah:schema:field name=\"note\" type=\"TEXT\"\n" +
		"\tNote string\n" +
		"}\n"
	if err := os.WriteFile(filepath.Join(models, "models.go"), []byte(model), 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(root, "ptah.yaml"), []byte("diff:\n  skip: [drop_table]\n"), 0o600); err != nil {
		cleanup()
		return "", nil, err
	}
	return root, cleanup, nil
}

func readGeneratedUpSQL(outDir string) (string, error) {
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return "", err
	}
	var sql strings.Builder
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(outDir, entry.Name()))
		if err != nil {
			return "", err
		}
		sql.Write(data)
		sql.WriteByte('\n')
	}
	if sql.Len() == 0 {
		return "", errors.New("no generated .up.sql file was produced")
	}
	return sql.String(), nil
}

func mysqlMigrateApplyRecordsState(bin, dbURL, label string) Result {
	fixture := label + "/apply-state"
	schema := migrateRuntimeIdentifier("ptah_rt_" + label)
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_first.sql":  "CREATE TABLE " + quoteMySQLIdentifier(schema) + "." + quoteMySQLIdentifier("users") + " (id integer PRIMARY KEY);\n",
		"2_second.sql": "CREATE TABLE " + quoteMySQLIdentifier(schema) + "." + quoteMySQLIdentifier("pets") + " (id integer PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := resetMySQLRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupMySQLRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", mysqlRuntimeURLForSchema(dbURL, schema),
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := compareMySQLTables(conn, schema, []string{"atlas_schema_revisions", "pets", "users"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := compareMySQLRevisions(conn, schema, []sqliteRevisionFact{
		{Version: "1", Description: "first", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
		{Version: "2", Description: "second", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		"apply created expected " + mysqlFamilyDisplayName(label) + " tables and Atlas revision rows", ""}
}

func mysqlMigrateTxtarCheckCommentSemantics(bin, dbURL, label string) Result {
	fixture := label + "/txtar-check-comment-semantics"
	schema := migrateRuntimeIdentifier("ptah_rt_" + label + "_check_comments")
	commentOpen := mysqlExecutableCommentOpen(label)
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_base.sql": "CREATE TABLE " + quoteMySQLIdentifier(schema) + ".base (id integer PRIMARY KEY);\n",
		"2_checks.sql": "-- atlas:txtar\n\n" +
			"-- checks/whole.sql --\n" + commentOpen + " SELECT 1 */;\n\n" +
			"-- checks/expression.sql --\nSELECT 0 " + commentOpen + " + 1 */;\n\n" +
			"-- checks/numeric.sql --\nSELECT " + commentOpen + "1234 + 1 */ = 1235;\n\n" +
			"-- migration.sql --\nCREATE TABLE " + quoteMySQLIdentifier(schema) + ".checked (id integer PRIMARY KEY);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := resetMySQLRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupMySQLRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", mysqlRuntimeURLForSchema(dbURL, schema),
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err != nil {
		return migrateRuntimeExit(fixture, "apply", output, err)
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	if detail := compareMySQLTables(conn, schema, []string{"atlas_schema_revisions", "base", "checked"}); detail != "" {
		return migrateRuntimeGap(fixture, "inspect", detail)
	}
	if detail := compareMySQLRevisions(conn, schema, []sqliteRevisionFact{
		{Version: "1", Description: "base", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
		{Version: "2", Description: "checks", Applied: 1, Total: 1, OperatorVersion: "Ptah"},
	}); detail != "" {
		return migrateRuntimeGap(fixture, "revisions", detail)
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		mysqlFamilyDisplayName(label) + " executable comments and short numeric comment bodies retained their SQL semantics in named checks", ""}
}

type mysqlTxtarCheckFailureScenario struct {
	fixtureSuffix string
	check         string
	outputParts   []string
	detail        string
}

func mysqlMigrateTxtarCheckHiddenStatements(bin, dbURL, label string) Result {
	schema := migrateRuntimeIdentifier("ptah_rt_" + label + "_check_hidden")
	return runMySQLTxtarCheckFailure(bin, dbURL, label, schema, mysqlTxtarCheckFailureScenario{
		fixtureSuffix: "txtar-check-hidden-statements",
		check: mysqlExecutableCommentOpen(label) + " SELECT 1; COMMIT; CREATE TABLE " +
			quoteMySQLIdentifier(schema) + ".hidden_must_not_run (id integer) */;",
		outputParts: []string{"one read-only SELECT statement", "got 3 statements"},
		detail:      "rejected multiple statements hidden in an executable comment before query execution; no migration ran",
	})
}

func mysqlMigrateTxtarCheckNumericBody(bin, dbURL, label string) Result {
	schema := migrateRuntimeIdentifier("ptah_rt_" + label + "_check_numeric")
	return runMySQLTxtarCheckFailure(bin, dbURL, label, schema, mysqlTxtarCheckFailureScenario{
		fixtureSuffix: "txtar-check-short-numeric-body",
		check:         mysqlExecutableCommentOpen(label) + "1234 SELECT 1 */;",
		outputParts:   []string{"check assertion must be a read-only SELECT statement"},
		detail:        "treated a short numeric executable-comment prefix as SQL body rather than a version guard; the non-SELECT assertion was refused before any migration ran",
	})
}

func runMySQLTxtarCheckFailure(
	bin, dbURL, label, schema string,
	scenario mysqlTxtarCheckFailureScenario,
) Result {
	fixture := label + "/" + scenario.fixtureSuffix
	const issue = "stokaro/ptah#964"
	_, migrations, cleanup, err := migrateRuntimeDir(map[string]string{
		"1_base.sql": "CREATE TABLE " + quoteMySQLIdentifier(schema) + ".base (id integer PRIMARY KEY);\n",
		"2_checks.sql": "-- atlas:txtar\n\n" +
			"-- checks/executable.sql --\n" + scenario.check + "\n\n" +
			"-- migration.sql --\nCREATE TABLE " + quoteMySQLIdentifier(schema) + ".body_must_not_run (id integer);\n",
	})
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer cleanup()
	if result := migrateRuntimeHash(bin, migrations, fixture); result != nil {
		return *result
	}
	if result := resetMySQLRuntimeSchema(dbURL, schema, fixture); result != nil {
		return *result
	}
	defer cleanupMySQLRuntimeSchema(dbURL, schema, fixture) //nolint:errcheck

	output, err := commandOutput(bin, []string{
		"migrate", "apply",
		"--url", mysqlRuntimeURLForSchema(dbURL, schema),
		"--dir", fileURL(migrations),
		"--revisions-schema", schema,
	})
	if err == nil {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			"invalid executable-comment check unexpectedly applied: " + oneLine(output), issue}
	}
	if detail := compareProcessExitCode(err, 1); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "apply", Gap,
			detail + ": " + oneLine(output), issue}
	}
	for _, part := range scenario.outputParts {
		if !strings.Contains(output, part) {
			return Result{migrateRuntimeProbeName, fixture, "diagnostic", Gap,
				fmt.Sprintf("apply output did not contain %q: %s", part, oneLine(output)), issue}
		}
	}

	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	defer func() { _ = conn.Close() }()
	// Ptah reads the checks of every pending file before it runs the first one, so
	// a check it refuses leaves the migration before it unapplied as well.
	if detail := compareMySQLTables(conn, schema, []string{"atlas_schema_revisions"}); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "inspect", Gap, detail, issue}
	}
	if detail := compareMySQLRevisions(conn, schema, nil); detail != "" {
		return Result{migrateRuntimeProbeName, fixture, "revisions", Gap, detail, issue}
	}
	return Result{migrateRuntimeProbeName, fixture, "inspect", OK,
		mysqlFamilyDisplayName(label) + " " + scenario.detail, ""}
}

// migrationsImportGolangMigrate exercises `ptah migrations import` end to end:
// a golang-migrate source directory is converted to Ptah's native format and the
// result must pass `ptah migrations validate`. This is Atlas OSS `migrate import`
// parity (stokaro/ptah#667). It needs no database.
func migrationsImportGolangMigrate(bin string) Result {
	return importRoundtripProbe(bin, "golang-migrate/import-roundtrip", map[string]string{
		"1_init.up.sql":      "CREATE TABLE users (id integer PRIMARY KEY);\n",
		"1_init.down.sql":    "DROP TABLE users;\n",
		"2_add_email.up.sql": "ALTER TABLE users ADD email text;\n", // no down -> placeholder
	}, 4, "golang-migrate import produced Ptah up/down pairs and a ptah.sum that validate accepts")
}

func migrationsImportGoose(bin string) Result {
	return importRoundtripProbe(bin, "goose/import-roundtrip", map[string]string{
		"20230101_init.sql": "-- +goose Up\n" +
			"-- +goose StatementBegin\nCREATE TABLE users (id integer PRIMARY KEY);\n-- +goose StatementEnd\n" +
			"-- +goose Down\nDROP TABLE users;\n",
		"20230102_add_email.sql": "-- +goose Up\nALTER TABLE users ADD email text;\n", // no down -> placeholder
	}, 4, "goose import produced Ptah up/down pairs (StatementBegin/End stripped) and a ptah.sum that validate accepts")
}

// migrationsImportFlyway exercises the Flyway-specific parts of the importer: a
// dotted version (V1.1, reassigned to a sequential Ptah version), an undo file
// (U1, imported as the versioned migration's down), and a repeatable (R__,
// imported as a one-time migration ordered last). Three source migrations ->
// six Ptah files.
func migrationsImportFlyway(bin string) Result {
	return importRoundtripProbe(bin, "flyway/import-roundtrip", map[string]string{
		"V1__init.sql":        "CREATE TABLE users (id integer PRIMARY KEY);\n",
		"U1__init.sql":        "DROP TABLE users;\n",                                 // undo -> down for V1
		"V1.1__add_email.sql": "ALTER TABLE users ADD email text;\n",                 // dotted -> remap; no undo -> placeholder
		"R__active_users.sql": "CREATE VIEW active_users AS SELECT id FROM users;\n", // repeatable -> one-time
	}, 6, "flyway import mapped dotted versions, paired the undo as a down, and imported the repeatable as a one-time migration that validate accepts")
}

// migrationsImportLiquibase exercises the Liquibase formatted-SQL parser: a
// single changelog whose `--changeset author:id` markers become migrations
// (sequential Ptah versions, author:id in the name) and whose `--rollback` lines
// become the down. Two changesets -> four Ptah files.
func migrationsImportLiquibase(bin string) Result {
	return importRoundtripProbe(bin, "liquibase/import-roundtrip", map[string]string{
		"changelog.sql": "--liquibase formatted sql\n" +
			"--changeset alice:create-users\n" +
			"CREATE TABLE users (id integer PRIMARY KEY);\n" +
			"--rollback DROP TABLE users;\n" +
			"--changeset bob:add-email\n" +
			"ALTER TABLE users ADD email text;\n", // no rollback -> placeholder down
	}, 4, "liquibase import split formatted-SQL changesets into Ptah up/down pairs (rollback as down) that validate accepts")
}

// importRoundtripProbe writes a source migration directory, runs
// `ptah migrations import` on it, and asserts the emitted Ptah directory passes
// `ptah migrations validate` and produces expectedFiles up/down files. It needs
// no database.
func importRoundtripProbe(bin, fixture string, sourceFiles map[string]string, expectedFiles int, okDetail string) Result {
	root, err := os.MkdirTemp("", "import-*")
	if err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	defer func() { _ = os.RemoveAll(root) }()

	source := filepath.Join(root, "source")
	out := filepath.Join(root, "out")
	if err := os.MkdirAll(source, 0o755); err != nil {
		return migrateRuntimeFail(fixture, "setup", err)
	}
	for name, sql := range sourceFiles {
		if err := os.WriteFile(filepath.Join(source, name), []byte(sql), 0o600); err != nil {
			return migrateRuntimeFail(fixture, "setup", err)
		}
	}

	if output, err := commandOutput(bin, []string{
		"migrations", "import", "--source-dir", source, "--migrations-dir", out,
	}); err != nil {
		return migrateRuntimeExit(fixture, "import", output, err)
	}

	validateOut, err := commandOutput(bin, []string{"migrations", "validate", "--dir", out})
	if err != nil {
		return migrateRuntimeExit(fixture, "validate", validateOut, err)
	}
	if !strings.Contains(validateOut, "matches ptah.sum") {
		return migrateRuntimeGap(fixture, "validate", "imported directory did not validate: "+oneLine(validateOut))
	}

	imported, err := os.ReadDir(out)
	if err != nil {
		return migrateRuntimeFail(fixture, "inspect", err)
	}
	sqlFiles := 0
	for _, entry := range imported {
		if strings.HasSuffix(entry.Name(), ".sql") {
			sqlFiles++
		}
	}
	// Each source migration -> an up + a down Ptah file (a missing down is
	// filled with a placeholder).
	if sqlFiles != expectedFiles {
		return migrateRuntimeGap(fixture, "inspect", fmt.Sprintf("expected %d imported .sql files, got %d", expectedFiles, sqlFiles))
	}
	return Result{migrateRuntimeProbeName, fixture, "import", OK, okDetail, ""}
}

func migrateRuntimeDir(files map[string]string) (string, string, func(), error) {
	root, err := os.MkdirTemp("", "migrate-runtime-*")
	if err != nil {
		return "", "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(root) }
	migrations := filepath.Join(root, "migrations")
	if err := os.MkdirAll(migrations, 0o755); err != nil {
		cleanup()
		return "", "", nil, err
	}
	for name, sql := range files {
		if err := os.WriteFile(filepath.Join(migrations, name), []byte(sql), 0o600); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	return root, migrations, cleanup, nil
}

func migrateRuntimeHash(bin, migrations, fixture string) *Result {
	output, err := commandOutput(bin, []string{"migrate", "hash", "--dir", fileURL(migrations)})
	if err != nil {
		result := migrateRuntimeExit(fixture, "hash", output, err)
		return &result
	}
	return nil
}

func openMigrateRuntimeConnection(dbURL string) (*dbschema.DatabaseConnection, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return dbschema.ConnectToDatabase(ctx, dbURL)
}

func openSQLiteRuntimeDB(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func sqliteTableNames(db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(context.Background(), `
SELECT name
FROM sqlite_schema
WHERE type = 'table'
  AND name NOT LIKE 'sqlite_%'
ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

func sqliteRevisionFacts(db *sql.DB) ([]sqliteRevisionFact, error) {
	rows, err := db.QueryContext(context.Background(), `
SELECT version, description, applied, total, operator_version
FROM atlas_schema_revisions
ORDER BY CAST(version AS INTEGER)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var revisions []sqliteRevisionFact
	for rows.Next() {
		var fact sqliteRevisionFact
		if err := rows.Scan(&fact.Version, &fact.Description, &fact.Applied, &fact.Total, &fact.OperatorVersion); err != nil {
			return nil, err
		}
		revisions = append(revisions, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return revisions, nil
}

func postgresRelationNames(conn *dbschema.DatabaseConnection, schema string) ([]string, error) {
	rows, err := conn.QueryContext(context.Background(), `
SELECT tablename
FROM pg_tables
WHERE schemaname = $1
UNION
SELECT relname
FROM pg_class
JOIN pg_namespace ON pg_namespace.oid = pg_class.relnamespace
WHERE pg_namespace.nspname = $1
  AND pg_class.relkind = 'S'
ORDER BY 1`, schema)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

func postgresRevisionFacts(conn *dbschema.DatabaseConnection, schema string) ([]sqliteRevisionFact, error) {
	rows, err := conn.QueryContext(context.Background(), `
SELECT version, description, applied, total, operator_version
FROM `+quotePostgresIdentifier(schema)+`.atlas_schema_revisions
ORDER BY CAST(version AS integer)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanRevisionFacts(rows)
}

func postgresIndexNames(conn *dbschema.DatabaseConnection, schema, table string) ([]string, error) {
	rows, err := conn.QueryContext(context.Background(), `
SELECT indexname
FROM pg_indexes
WHERE schemaname = $1
  AND tablename = $2
ORDER BY indexname`, schema, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

func mysqlTableNames(conn *dbschema.DatabaseConnection, schema string) ([]string, error) {
	rows, err := conn.QueryContext(context.Background(), `
SELECT table_name
FROM information_schema.tables
WHERE table_schema = ?
ORDER BY table_name`, schema)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return names, nil
}

func mysqlRevisionFacts(conn *dbschema.DatabaseConnection, schema string) ([]sqliteRevisionFact, error) {
	rows, err := conn.QueryContext(context.Background(), `
SELECT version, description, applied, total, operator_version
FROM `+quoteMySQLIdentifier(schema)+`.atlas_schema_revisions
ORDER BY CAST(version AS SIGNED)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanRevisionFacts(rows)
}

func scanRevisionFacts(rows *sql.Rows) ([]sqliteRevisionFact, error) {
	var revisions []sqliteRevisionFact
	for rows.Next() {
		var fact sqliteRevisionFact
		if err := rows.Scan(&fact.Version, &fact.Description, &fact.Applied, &fact.Total, &fact.OperatorVersion); err != nil {
			return nil, err
		}
		revisions = append(revisions, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return revisions, nil
}

func compareSQLiteTables(db *sql.DB, want []string) string {
	got, err := sqliteTableNames(db)
	if err != nil {
		return "inspect SQLite tables failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("SQLite tables = %v, want %v", got, want)
}

func compareSQLiteRevisions(db *sql.DB, want []sqliteRevisionFact) string {
	got, err := sqliteRevisionFacts(db)
	if err != nil {
		return "inspect Atlas revision rows failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("Atlas revision rows = %v, want %v", got, want)
}

func comparePostgresRelations(conn *dbschema.DatabaseConnection, schema string, want []string) string {
	got, err := postgresRelationNames(conn, schema)
	if err != nil {
		return "inspect PostgreSQL relations failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("PostgreSQL relations in schema %s = %v, want %v", schema, got, want)
}

func comparePostgresRevisions(conn *dbschema.DatabaseConnection, schema string, want []sqliteRevisionFact) string {
	got, err := postgresRevisionFacts(conn, schema)
	if err != nil {
		return "inspect PostgreSQL Atlas revision rows failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("PostgreSQL Atlas revision rows = %v, want %v", got, want)
}

func comparePostgresIndexes(conn *dbschema.DatabaseConnection, schema, table string, want []string) string {
	got, err := postgresIndexNames(conn, schema, table)
	if err != nil {
		return "inspect PostgreSQL indexes failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("PostgreSQL indexes on %s.%s = %v, want %v", schema, table, got, want)
}

func compareMySQLTables(conn *dbschema.DatabaseConnection, schema string, want []string) string {
	got, err := mysqlTableNames(conn, schema)
	if err != nil {
		return "inspect MySQL tables failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("MySQL tables in schema %s = %v, want %v", schema, got, want)
}

func compareMySQLRevisions(conn *dbschema.DatabaseConnection, schema string, want []sqliteRevisionFact) string {
	got, err := mysqlRevisionFacts(conn, schema)
	if err != nil {
		return "inspect MySQL Atlas revision rows failed: " + oneLine(err.Error())
	}
	if slices.Equal(got, want) {
		return ""
	}
	return fmt.Sprintf("MySQL Atlas revision rows = %v, want %v", got, want)
}

func sqliteURL(path string) string {
	return "sqlite://" + filepath.ToSlash(path)
}

func migrateRuntimeIdentifier(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
}

func quotePostgresIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func quoteMySQLIdentifier(identifier string) string {
	return "`" + strings.ReplaceAll(identifier, "`", "``") + "`"
}

func mysqlFamilyDisplayName(label string) string {
	if label == "mariadb" {
		return "MariaDB"
	}
	return "MySQL"
}

func mysqlExecutableCommentOpen(label string) string {
	if label == "mariadb" {
		return "/*M!"
	}
	return "/*!"
}

func cleanupPostgresRuntimeSchema(dbURL, schema, fixture string) *Result {
	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		result := migrateRuntimeFail(fixture, "cleanup", err)
		return &result
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quotePostgresIdentifier(schema)+" CASCADE")
	if err != nil {
		result := migrateRuntimeFail(fixture, "cleanup", err)
		return &result
	}
	return nil
}

// mysqlRuntimeURLForSchema returns dbURL with its database replaced by schema.
//
// The MySQL-family fixtures migrate a scratch database of their own, and the
// statements they apply name it. Ptah refuses that under tx-mode file when the
// connection is scoped somewhere else -- it verifies every target table is
// InnoDB by reading information_schema for the connection's schema, and it
// cannot make that guarantee for a database it is not connected to. The message
// says as much: "use a connection scoped to that database or tx-mode none".
//
// So the fixture connects where a user would. Scoping the URL is not a way
// around the refusal; it is the supported spelling of what these fixtures are
// for, and the cross-database form they used instead was incidental scaffolding.
//
// Both URL shapes CI and local runs use are handled: the driver DSN form
// mysql://user:pw@tcp(host:port)/db and the plain mysql://user:pw@host:port/db.
// The authority never contains a slash in either, so the first one after the
// scheme starts the database, and anything from "?" on is carried through.
func mysqlRuntimeURLForSchema(dbURL, schema string) string {
	scheme, rest, ok := strings.Cut(dbURL, "://")
	if !ok {
		return dbURL
	}
	authority, tail, ok := strings.Cut(rest, "/")
	if !ok {
		return dbURL + "/" + schema
	}
	suffix := ""
	if _, query, found := strings.Cut(tail, "?"); found {
		suffix = "?" + query
	}
	return scheme + "://" + authority + "/" + schema + suffix
}

// resetMySQLRuntimeSchema drops the scratch database and creates it empty.
//
// Creating it is the fixture's job now that the connection is scoped to it: a
// connection cannot select a database that does not exist. It used to appear as
// a side effect of Ptah provisioning the revisions schema, which made the
// fixture depend on the order two unrelated things happened in.
func resetMySQLRuntimeSchema(dbURL, schema, fixture string) *Result {
	if result := cleanupMySQLRuntimeSchema(dbURL, schema, fixture); result != nil {
		return result
	}
	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		result := migrateRuntimeFail(fixture, "setup", err)
		return &result
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(
		context.Background(),
		"CREATE SCHEMA "+quoteMySQLIdentifier(schema),
	); err != nil {
		result := migrateRuntimeFail(fixture, "setup", err)
		return &result
	}
	return nil
}

func cleanupMySQLRuntimeSchema(dbURL, schema, fixture string) *Result {
	conn, err := openMigrateRuntimeConnection(dbURL)
	if err != nil {
		result := migrateRuntimeFail(fixture, "cleanup", err)
		return &result
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quoteMySQLIdentifier(schema))
	if err != nil {
		result := migrateRuntimeFail(fixture, "cleanup", err)
		return &result
	}
	return nil
}

func migrateRuntimeFail(fixture, stage string, err error) Result {
	return Result{migrateRuntimeProbeName, fixture, stage, Fail, err.Error(), ""}
}

func migrateRuntimeGap(fixture, stage, detail string) Result {
	return Result{migrateRuntimeProbeName, fixture, stage, Gap, detail, "stokaro/ptah#648"}
}

func migrateRuntimeExit(fixture, stage, output string, err error) Result {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return migrateRuntimeGap(fixture, stage, oneLine(output))
	}
	return migrateRuntimeFail(fixture, stage, err)
}
