package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Recovery of a MariaDB or MySQL database from its dumps and archived binary logs. The work is
// done in a temporary server that listens on a socket only, takes no part in replication
// and is removed afterwards. The live server is read, and written to only by Undelete with
// Apply set.

// RecoverOptions are the options shared by the recovery commands.
type RecoverOptions struct {
	DB     string
	Server string // host name whose binary logs to use; that of the live server if empty
	Memory string // buffer pool of the temporary server
	Whole  bool   // load the whole dump even if only some tables are needed
}

type UndeleteOptions struct {
	RecoverOptions
	GTID         string
	Out          string // file for the INSERT statements
	Apply        bool
	User         string // live user for Apply, with its password in MYSQL_PWD; remote.user if empty
	FireTriggers bool
	AllowReplica bool // apply even if the live server replicates from another one
}

type RestoreOptions struct {
	RecoverOptions
	To     time.Time // recover everything before this time, or
	Before string    // everything before this GTID
	Tables []string  // all if empty
	Out    string
}

type FindOptions struct {
	RecoverOptions
	Table        string
	Since, Until time.Time
	MinRows      int
	Limit        int
}

const (
	schemaDB = "monodb_schema" // the live table definitions
	beforeDB = "monodb_before" // affected tables as they were before the DELETE
	lostDB   = "monodb_lost"   // the rows it removed
)

type recovery struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	opts   RecoverOptions
	dir    string
	logs   []archivedLog
	daemon []string // command line of the temporary server
	server *exec.Cmd
	db     *sql.DB // the temporary server

	definers map[string]bool // accounts created there

	version       int  // of the temporary server, for MySQL: 50744 is 5.7.44
	logsHaveGTIDs bool // the binary logs read last
}

func newRecovery(ctx context.Context, opts RecoverOptions) (*recovery, error) {
	if params.Database != "mysql" {
		return nil, errors.New("recovery needs database: mysql")
	}
	if opts.DB == "" {
		return nil, errors.New("-db is required")
	}
	// Bring the archive up to now. When the server is gone the archive has to do as it is.
	if err := archiveBinlogs(); err != nil {
		logger.Warn("Couldn't bring the binary log archive up to date, continuing with what it holds: " + err.Error())
	}
	files, err := listArchive(ctx, "Binlog/")
	if err != nil {
		return nil, err
	}
	if opts.Server == "" {
		opts.Server, err = binlogServer(files)
		if err != nil {
			return nil, err
		}
	}
	logs := archivedLogs(files, opts.Server)
	if len(logs) == 0 {
		return nil, errors.New("no archived binary logs of " + opts.Server)
	}
	workDir := params.MySQL.BinlogWorkDir
	if workDir == "" {
		workDir = defaultBinlogWorkDir
	}
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(workDir, "recover-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	return &recovery{ctx: ctx, cancel: cancel, opts: opts, dir: dir, logs: logs, definers: map[string]bool{}}, nil
}

func (r *recovery) close() {
	defer r.cancel(nil)
	if r.db != nil {
		_ = r.db.Close()
	}
	if r.server != nil {
		_ = r.server.Process.Kill()
		_ = r.server.Wait()
	}
	if err := os.RemoveAll(r.dir); err != nil {
		logger.Error("Couldn't remove " + r.dir + ": " + err.Error())
	}
}

func binlogServer(files []archivedFile) (string, error) {
	if live, err := openLive(); err == nil {
		defer func() { _ = live.Close() }()
		var host string
		if live.QueryRow("SELECT @@hostname").Scan(&host) == nil {
			return host, nil
		}
	}
	var hosts []string
	for _, f := range files {
		if parts := strings.Split(f.key, "/"); len(parts) == 3 && !slices.Contains(hosts, parts[1]) {
			hosts = append(hosts, parts[1])
		}
	}
	if len(hosts) != 1 {
		return "", fmt.Errorf("the live server is unreachable and the archive holds binary logs of %d servers %v; choose one with -server", len(hosts), hosts)
	}
	return hosts[0], nil
}

func openLive() (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = params.Remote.User, params.Remote.Password
	cfg.Net, cfg.Addr = "tcp", params.Remote.Host+":"+params.Remote.Port
	cfg.Timeout = 5 * time.Second
	return sql.Open("mysql", cfg.FormatDSN())
}

// openLiveAs connects as the user of an Apply, with the password from MYSQL_PWD.
func openLiveAs(user string) (*sql.DB, error) {
	if user == "" || user == params.Remote.User {
		return openLive()
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = user, os.Getenv("MYSQL_PWD")
	cfg.Net, cfg.Addr = "tcp", params.Remote.Host+":"+params.Remote.Port
	cfg.Timeout = 5 * time.Second
	return sql.Open("mysql", cfg.FormatDSN())
}

// checkNotReplica keeps an Apply from making a replica differ from its primary.
func checkNotReplica(opts UndeleteOptions) error {
	live, err := openLiveAs(opts.User)
	if err != nil {
		return err
	}
	defer func() { _ = live.Close() }()
	replica, err := isReplica(live)
	if err != nil {
		return fmt.Errorf("nothing was changed; couldn't check whether the live server is a replica: %w", err)
	}
	if replica {
		return errors.New("nothing was changed; " + params.Remote.Host + " is a replica, so load " + opts.Out + " into its primary instead. If it is a primary as well, use -allow-replica")
	}
	return nil
}

// FindDeletes prints the transactions that deleted the most rows, and every DROP and TRUNCATE.
func FindDeletes(ctx context.Context, opts FindOptions, out io.Writer) error {
	r, err := newRecovery(ctx, opts.RecoverOptions)
	if err != nil {
		return err
	}
	defer r.close()

	var found []transaction
	for i, log := range r.logs {
		if i+1 < len(r.logs) && r.logs[i+1].created.Before(opts.Since) {
			continue
		}
		if !opts.Until.IsZero() && log.created.After(opts.Until) {
			break
		}
		path, err := r.fetchLog(log)
		if err != nil {
			return err
		}
		err = r.scanLog(path, func(t transaction) bool {
			rows := t.deleted(opts.DB, opts.Table)
			if !t.time.Before(opts.Since) && (opts.Until.IsZero() || !t.time.After(opts.Until)) &&
				(rows >= opts.MinRows && rows > 0 || t.drops(opts.DB, opts.Table)) {
				t.log = i
				found = append(found, t)
			}
			return true
		})
		_ = os.Remove(path)
		if err != nil {
			return err
		}
	}
	// The biggest ones, shown in the order they happened.
	slices.SortStableFunc(found, func(a, b transaction) int {
		if a.ddl != b.ddl {
			if a.ddl {
				return -1
			}
			return 1
		}
		return b.deleted(opts.DB, opts.Table) - a.deleted(opts.DB, opts.Table)
	})
	dropped := max(0, len(found)-opts.Limit)
	found = found[:len(found)-dropped]
	slices.SortFunc(found, func(a, b transaction) int { return comparePoints(point{a.log, a.start}, point{b.log, b.start}) })

	if len(found) == 0 {
		_, err = fmt.Fprintln(out, "No matching deletes in the archived binary logs of "+r.opts.Server)
		return err
	}
	for _, t := range found {
		what := "DDL"
		if !t.ddl {
			var parts []string
			for _, name := range t.tables(opts.DB) {
				parts = append(parts, fmt.Sprintf("%s: %d", name, t.changes[opts.DB+"."+name].deletes))
			}
			what = strings.Join(parts, ", ") + " rows"
		}
		if _, err := fmt.Fprintf(out, "%s  %-14s %s\n    %s\n", t.time.Format("2006-01-02 15:04:05"), t.gtid, what, t.statement); err != nil {
			return err
		}
	}
	if dropped > 0 {
		_, err = fmt.Fprintf(out, "%d smaller ones not shown\n", dropped)
	}
	return err
}

// Undelete finds the rows a transaction deleted, those removed by ON DELETE CASCADE
// included, and writes INSERT statements for them. With Apply it runs them on the live
// server, where rows that exist by now are left alone.
func Undelete(ctx context.Context, opts UndeleteOptions, out io.Writer) (err error) {
	r, err := newRecovery(ctx, opts.RecoverOptions)
	if err != nil {
		return err
	}
	defer r.close()
	defer func() { err = r.explain(err) }()

	at, t, err := r.findTransaction(opts.GTID)
	if err != nil {
		return err
	}
	if t.ddl {
		return fmt.Errorf("%s is not a DELETE but: %s\nrecover the table with: monodb-backup restore -db %s -before %s", t.gtid, t.statement, opts.DB, t.gtid)
	}
	tables := t.tables(opts.DB)
	if len(tables) == 0 {
		return fmt.Errorf("%s deleted no rows in %s", t.gtid, opts.DB)
	}
	if err := r.startServer(); err != nil {
		return err
	}

	reason, load := "", tables
	schemaErr := r.copyLiveSchema()
	err = schemaErr
	if err == nil {
		err = r.lostFromBinlog(at, t, tables)
	}
	if err != nil {
		reason = err.Error()
		if schemaErr == nil {
			if tables, err = r.withCascades(schemaDB, tables); err != nil {
				return err
			}
			if load, err = r.withParents(schemaDB, tables); err != nil {
				return err
			}
		}
		if err := r.lostFromDump(at, t, tables, load); err != nil {
			return err
		}
	}
	lost, err := r.tablesParentsFirst(lostDB)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "%s  %s\n    %s\n", t.time.Format("2006-01-02 15:04:05"), t.gtid, t.statement); err != nil {
		return err
	}
	if reason != "" {
		_, _ = fmt.Fprintln(out, "Used the last dump and the binary logs: "+reason)
	} else {
		_, _ = fmt.Fprintln(out, "Used the binary log only, no dump was needed")
	}
	counts := map[string]int{}
	for _, name := range lost {
		var n int
		if err := r.db.QueryRow("SELECT COUNT(*) FROM " + lostDB + "." + quote(name)).Scan(&n); err != nil {
			return err
		}
		counts[name] = n
	}
	lost = slices.DeleteFunc(lost, func(name string) bool { return counts[name] == 0 })
	for _, name := range lost {
		_, _ = fmt.Fprintf(out, "  %-30s %d deleted rows found\n", name, counts[name])
	}
	if err := r.exportRows(lost, opts.Out); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "INSERT statements: "+opts.Out)

	triggers, err := insertTriggers(opts.DB, lost)
	if err != nil {
		if opts.Apply {
			return err
		}
		logger.Warn("Couldn't check the live server for INSERT triggers: " + err.Error())
	}
	if len(triggers) > 0 {
		_, _ = fmt.Fprintln(out, "INSERT triggers on the live server would fire for these rows: "+strings.Join(triggers, ", "))
		if opts.Apply && !opts.FireTriggers {
			return errors.New("nothing was changed; use -fire-triggers to accept that, or adapt and load " + opts.Out + " yourself")
		}
	}
	if !opts.Apply {
		_, _ = fmt.Fprintln(out, "Nothing was changed. Run again with -apply to insert the rows into the live server")
		return nil
	}
	if !opts.AllowReplica {
		if err := checkNotReplica(opts); err != nil {
			return err
		}
	}
	circular, err := r.circularTables(lost)
	if err != nil {
		return err
	}
	inserted, err := r.applyRows(opts)
	// A row is skipped when the one it refers to comes later. That one is there in the next round.
	for more := inserted; err == nil && len(circular) > 0 && len(triggers) == 0 && len(more) > 0; {
		if more, err = r.applyRows(opts); err == nil {
			maps.DeleteFunc(more, func(_ string, n int) bool { return n == 0 })
			for name, n := range more {
				inserted[name] += n
			}
		}
	}
	skipped := false
	for _, name := range lost {
		_, _ = fmt.Fprintf(out, "  %-30s %d inserted, %d skipped\n", name, inserted[name], counts[name]-inserted[name])
		skipped = skipped || inserted[name] < counts[name] && slices.Contains(circular, name)
	}
	if err != nil {
		return fmt.Errorf("stopped part way, it is safe to run again: %w", err)
	}
	if skipped {
		_, _ = fmt.Fprintln(out, "Foreign keys go in a circle here ("+strings.Join(circular, ", ")+"). Rows that need each other are among the skipped ones; to add them, check "+opts.Out+" and load it with foreign_key_checks = 0")
	}
	return nil
}

// Restore writes a dump of the database as it was at a point in time.
func Restore(ctx context.Context, opts RestoreOptions, out io.Writer) (err error) {
	if opts.To.IsZero() == (opts.Before == "") {
		return errors.New("give either -to or -before")
	}
	r, err := newRecovery(ctx, opts.RecoverOptions)
	if err != nil {
		return err
	}
	defer r.close()
	defer func() { err = r.explain(err) }()

	stop := stopPoint{until: opts.To}
	if opts.Before != "" {
		at, t, err := r.findTransaction(opts.Before)
		if err != nil {
			return err
		}
		stop = stopPoint{log: at, pos: t.start, until: t.time}
	} else if opts.To.After(time.Now()) {
		return errors.New("-to is in the future")
	}
	if err := r.startServer(); err != nil {
		return err
	}
	load := opts.Tables
	if opts.Whole {
		load = nil
	}
	if load != nil {
		if err := r.copyLiveSchema(); err != nil {
			logger.Warn("Going by the foreign keys in the dump only: " + err.Error())
		} else if load, err = r.withParents(schemaDB, load); err != nil {
			return err
		}
	}
	if err := r.needDisk(r.liveSize(load)*3/2 + 2*replayBatch); err != nil {
		return err
	}
	if _, err := r.rebuild(stop, opts.Tables, load, false); err != nil {
		return err
	}

	f, err := os.OpenFile(opts.Out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	// Without LOCK TABLES and DISABLE KEYS, which can block a Galera cluster in use when the dump is loaded there.
	cmd := r.localDump(append([]string{"--single-transaction", "--quick", "--routines", "--triggers", "--events",
		"--skip-add-locks", "--skip-disable-keys", r.opts.DB}, opts.Tables...)...)
	cmd.Stdout = zw
	if err := errors.Join(run(cmd), zw.Close(), f.Close()); err != nil {
		_ = os.Remove(opts.Out)
		return err
	}
	_, err = fmt.Fprintln(out, "Wrote "+opts.Out)
	return err
}

// --- the temporary server ---

func (r *recovery) startServer() error {
	daemon := "mariadbd"
	if hasMySQLTools() {
		daemon = "mysqld"
	}
	name, err := exec.LookPath(daemon)
	if err != nil {
		if name, err = exec.LookPath("/usr/sbin/" + daemon); err != nil {
			return errors.New(daemon + " is not installed on this machine; recovery needs the database server package, not a running server")
		}
	}
	if err := checkFlavor(); err != nil {
		return err
	}
	if err := r.needDisk(gb); err != nil { // its system tables and redo log
		return err
	}
	go r.watchDisk()
	base := filepath.Dir(filepath.Dir(name))
	data, socket := filepath.Join(r.dir, "data"), filepath.Join(r.dir, "s")
	// A starting server deletes the temporary tables in its tmpdir, those of the live server in /tmp included.
	tmp := filepath.Join(r.dir, "tmp")
	if err := os.Mkdir(tmp, 0700); err != nil {
		return err
	}
	args := []string{"--no-defaults", "--basedir=" + base, "--datadir=" + data, "--tmpdir=" + tmp}
	if os.Geteuid() == 0 {
		args = append(args, "--user=root") // the directory is readable by root only
	}
	install := r.command("mariadb-install-db", append(slices.Clone(args), "--auth-root-authentication-method=normal", "--skip-test-db")...)
	special := []string{"--innodb-log-file-size=256M"}
	if hasMySQLTools() {
		if r.version, err = serverVersion(name); err != nil {
			return err
		}
		if r.version >= 80030 {
			special = []string{"--innodb-redo-log-capacity=512M"}
		}
		if r.version >= 80011 {
			special = append(special, "--mysqlx=OFF")
		}
		install = r.command(name, append(slices.Clone(args), "--initialize-insecure")...)
		if r.version < 50700 {
			// The defaults of later versions, without which tables with long rows or indexes can't be created.
			special = append(special, "--innodb-file-per-table=ON", "--innodb-file-format=Barracuda", "--innodb-large-prefix=ON")
			install = r.command(name, slices.Concat(args, special, []string{"--bootstrap", "--skip-log-bin"})...)
			if install.Stdin, err = systemTables(base); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(data, "mysql"), 0700); err != nil {
				return err
			}
		}
	}
	if err := run(install); err != nil {
		return err
	}
	r.daemon = append(append([]string{name}, append(args, special...)...), "--socket="+socket, "--pid-file="+filepath.Join(r.dir, "pid"),
		"--default-time-zone=+00:00", // that of exportRows; not every mysqldump --compact switches to it
		"--skip-networking", "--skip-log-bin", "--event-scheduler=OFF", "--sql-mode=NO_AUTO_VALUE_ON_ZERO",
		"--max-allowed-packet=1G", "--innodb-buffer-pool-size="+r.opts.Memory,
		"--innodb-flush-log-at-trx-commit=0", "--skip-innodb-doublewrite")
	return r.launchServer()
}

var versionNumber = regexp.MustCompile(`Ver (\d+)\.(\d+)\.(\d+)`)

// serverVersion returns the version of a MySQL server program, 50744 for 5.7.44.
func serverVersion(program string) (int, error) {
	out, err := exec.Command(program, "--no-defaults", "--version").Output()
	m := versionNumber.FindSubmatch(out)
	if m == nil {
		return 0, errors.Join(fmt.Errorf("%s doesn't tell its version: %s", program, out), err)
	}
	version := 0
	for _, part := range m[1:] {
		n, _ := strconv.Atoi(string(part))
		version = version*100 + n
	}
	return version, nil
}

// systemTables returns the statements that create the system tables before MySQL 5.7. Its
// mysql_install_db runs the same ones, but needs Perl and writes a my.cnf outside of the data directory.
func systemTables(base string) (io.Reader, error) {
	script := "USE mysql;\n"
	for _, name := range []string{"mysql_system_tables.sql", "mysql_system_tables_data.sql"} {
		text, err := os.ReadFile(filepath.Join(base, "share", "mysql", name))
		if err != nil {
			if text, err = os.ReadFile(filepath.Join(base, "share", name)); err != nil {
				return nil, err
			}
		}
		for line := range strings.Lines(string(text)) {
			if !strings.Contains(line, "@current_hostname") {
				script += line
			}
		}
	}
	return strings.NewReader(script), nil
}

func (r *recovery) stopServer() error {
	if hasMySQLTools() && r.version < 50709 { // no SHUTDOWN statement
		if err := r.server.Process.Signal(syscall.SIGTERM); err != nil {
			return err
		}
	} else if err := r.exec("SHUTDOWN"); err != nil {
		return err
	}
	_ = r.db.Close()
	err := r.server.Wait()
	r.db, r.server = nil, nil
	return err
}

func (r *recovery) launchServer(extra ...string) error {
	logPath := filepath.Join(r.dir, "server.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	args := slices.Concat(r.daemon[1:], extra)
	switch {
	case !hasMySQLTools(), r.version < 50700 && (len(extra) == 0 || !r.logsHaveGTIDs):
	case len(extra) == 0:
		args = append(args, "--gtid-mode=OFF")
	case r.version < 50700: // takes only relay logs with GTIDs when it is on, and only those without when it is off
		args = append(args, "--gtid-mode=ON", "--enforce-gtid-consistency", "--log-slave-updates", "--binlog-format=ROW", "--log-bin="+filepath.Join(r.dir, "data", "replayed"))
	default:
		args = append(args, "--gtid-mode=OFF_PERMISSIVE") // takes relay logs with and without GTIDs
	}
	cmd := r.background(r.daemon[0], args...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	r.server = cmd

	cfg := mysql.NewConfig()
	cfg.User, cfg.Net, cfg.Addr = "root", "unix", filepath.Join(r.dir, "s")
	cfg.Logger = &mysql.NopLogger{}                              // it would report each stop of the server
	if hasMySQLTools() && r.version < 50700 && r.logsHaveGTIDs { // its binary log is on
		cfg.Params = map[string]string{"sql_log_bin": "0"}
	}
	if r.db, err = sql.Open("mysql", cfg.FormatDSN()); err != nil {
		return err
	}
	r.db.SetMaxOpenConns(1)
	for range 240 {
		if err = r.db.PingContext(r.ctx); err == nil {
			if len(extra) == 0 {
				logger.Info("Temporary server started in " + r.dir)
			}
			return nil
		}
		if r.ctx.Err() != nil {
			return r.ctx.Err()
		}
		time.Sleep(250 * time.Millisecond)
	}
	tail, _ := os.ReadFile(logPath)
	return fmt.Errorf("temporary server didn't start: %w\n%s", err, tail[max(0, len(tail)-1500):])
}

// checkFlavor compares the live server with the programs on this machine.
func checkFlavor() error {
	live, err := openLive()
	if err != nil {
		return err
	}
	defer func() { _ = live.Close() }()
	var version string
	if err := live.QueryRow("SELECT VERSION()").Scan(&version); err == nil && strings.Contains(version, "MariaDB") == hasMySQLTools() {
		return errors.New("the live server is " + version + ", but this machine has the programs of the other one; MariaDB and MySQL can't read each other's binary logs")
	}
	return nil
}

func (r *recovery) command(name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(r.ctx, mysqlTool(name), args...)
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// background runs a command at the lowest CPU and disk priority, since the machine may be
// running the live server too.
func (r *recovery) background(name string, args ...string) *exec.Cmd {
	name = mysqlTool(name)
	for _, wrap := range [][]string{{"ionice", "-c", "3"}, {"nice", "-n", "19"}} {
		if ok, _ := isCommandAvailable(wrap[0]); ok {
			args = append(append(slices.Clone(wrap[1:]), name), args...)
			name = wrap[0]
		}
	}
	return r.command(name, args...)
}

// local is a client command for the temporary server.
func (r *recovery) local(name string, args ...string) *exec.Cmd {
	cmd := r.background(name, append([]string{"--no-defaults", "--socket=" + filepath.Join(r.dir, "s"), "--user=root",
		"--max-allowed-packet=1G", "--default-character-set=utf8mb4"}, args...)...)
	// MYSQL_PWD is for the live server.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "MYSQL_PWD=") })
	return cmd
}

func (r *recovery) localDump(args ...string) *exec.Cmd {
	return r.local("mariadb-dump", dumpArgs(args)...)
}

// dumpArgs keeps MySQL's GTIDs out of a dump: they would turn off binary logging in the session that loads it.
func dumpArgs(args []string) []string {
	if hasMySQLTools() && programHas("mysqldump", "--set-gtid-purged") {
		return append([]string{"--set-gtid-purged=OFF"}, args...)
	}
	return args
}

// live is a client command for the live server.
func (r *recovery) live(user, name string, args ...string) *exec.Cmd {
	cmd := r.command(name, append([]string{"--host=" + params.Remote.Host, "--port=" + params.Remote.Port,
		"--user=" + cmp.Or(user, params.Remote.User), "--default-character-set=utf8mb4"}, args...)...)
	cmd.Env = os.Environ()
	if user == "" || user == params.Remote.User {
		cmd.Env = append(cmd.Env, "MYSQL_PWD="+params.Remote.Password)
	}
	return cmd
}

func (r *recovery) exec(queries ...string) error {
	for _, q := range queries {
		if _, err := r.db.ExecContext(r.ctx, q); err != nil {
			return fmt.Errorf("%w in: %.300s", err, q)
		}
	}
	return nil
}

func (r *recovery) strings(query string, args ...any) ([]string, error) {
	rows, err := r.db.QueryContext(r.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}

func quote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func run(cmd *exec.Cmd) error {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return commandError(cmd, err, &stderr)
	}
	return nil
}

func commandError(cmd *exec.Cmd, err error, stderr *bytes.Buffer) error {
	msg := strings.TrimSpace(stderr.String())
	name := filepath.Base(cmd.Path)
	for _, arg := range cmd.Args {
		if base := filepath.Base(arg); strings.HasPrefix(base, "mariadb") || strings.HasPrefix(base, "mysql") || arg == "7z" { // behind nice and ionice
			name = filepath.Base(arg)
			break
		}
	}
	return fmt.Errorf("%s: %w: %s", name, err, msg[max(0, len(msg)-1500):])
}

// pipe runs "from | to" and fails when either of them does.
func pipe(from, to *exec.Cmd) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	var fromErr, toErr bytes.Buffer
	from.Stdout, from.Stderr = pw, &fromErr
	to.Stdin, to.Stderr = pr, &toErr
	if err := to.Start(); err != nil {
		return errors.Join(err, pr.Close(), pw.Close())
	}
	err = from.Start()
	_, _ = pr.Close(), pw.Close()
	if err == nil {
		err = from.Wait()
	}
	if err2 := to.Wait(); err2 != nil { // the reason why "from" lost its reader, if both failed
		return commandError(to, err2, &toErr)
	}
	if err != nil {
		return commandError(from, err, &fromErr)
	}
	return nil
}

// --- finding the deleted rows ---

// copyLiveSchema creates schemaDB with the live table definitions.
func (r *recovery) copyLiveSchema() error {
	if err := r.exec("CREATE DATABASE " + schemaDB); err != nil {
		return err
	}
	dump := r.live("", "mariadb-dump", dumpArgs([]string{"--no-data", "--skip-triggers", "--skip-lock-tables", "--single-transaction", r.opts.DB})...)
	if err := pipe(dump, r.local("mariadb", schemaDB)); err != nil {
		return fmt.Errorf("couldn't copy the live table definitions: %w", err)
	}
	return nil
}

// lostFromBinlog fills lostDB from the row images in the binary log alone. That misses
// rows removed by foreign keys, which InnoDB doesn't log, so it fails when there are any
// such keys; also when the transaction did more than delete, when binlog_row_image left
// columns out, and with MySQL.
func (r *recovery) lostFromBinlog(at int, t transaction, tables []string) error {
	if hasMySQLTools() {
		return errors.New("mysqlbinlog can't turn a DELETE around")
	}
	for name, c := range t.changes {
		if c.inserts+c.updates > 0 {
			return errors.New("the transaction also changed " + name)
		}
	}
	keys, err := r.strings("SELECT CONCAT(TABLE_NAME, ' has a foreign key to ', REFERENCED_TABLE_NAME, ' with ON DELETE ', DELETE_RULE) "+
		"FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND DELETE_RULE IN ('CASCADE', 'SET NULL') AND FIND_IN_SET(REFERENCED_TABLE_NAME, ?)",
		schemaDB, strings.Join(tables, ","))
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		return errors.New(strings.Join(keys, "; "))
	}
	for _, name := range tables {
		var columns int
		if err := r.db.QueryRow("SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", schemaDB, name).Scan(&columns); err != nil {
			return err
		}
		if logged := t.changes[r.opts.DB+"."+name].columns; logged != columns {
			return fmt.Errorf("the binary log holds %d of %d columns of %s", logged, columns, name)
		}
	}
	// LIKE leaves the foreign keys out, so that the rows go in without their parents.
	if err := r.exec("CREATE DATABASE " + quote(r.opts.DB)); err != nil {
		return err
	}
	for _, name := range tables {
		if err := r.exec("CREATE TABLE " + quote(r.opts.DB) + "." + quote(name) + " LIKE " + schemaDB + "." + quote(name)); err != nil {
			return err
		}
	}
	path, err := r.fetchLog(r.logs[at])
	if err != nil {
		return err
	}
	undo := r.background("mariadb-binlog", "--no-defaults", "--flashback", "--database="+r.opts.DB,
		"--start-position="+strconv.FormatInt(t.start, 10), "--stop-position="+strconv.FormatInt(t.end, 10), path)
	if err := pipe(undo, r.local("mariadb")); err != nil {
		return fmt.Errorf("couldn't read the rows from the binary log: %w", err)
	}
	if err := r.exec("CREATE DATABASE " + lostDB); err != nil {
		return err
	}
	for _, name := range tables {
		if _, err := r.primaryKey(r.opts.DB, name); err != nil {
			return err
		}
		var n int
		if err := r.db.QueryRow("SELECT COUNT(*) FROM " + quote(r.opts.DB) + "." + quote(name)).Scan(&n); err != nil {
			return err
		}
		if want := t.changes[r.opts.DB+"."+name].deletes; n != want {
			return fmt.Errorf("the binary log gave %d of %d rows of %s", n, want, name)
		}
		if err := r.exec("RENAME TABLE " + quote(r.opts.DB) + "." + quote(name) + " TO " + lostDB + "." + quote(name)); err != nil {
			return err
		}
	}
	return nil
}

// lostFromDump rebuilds the tables in load, among them tables and those that a cascade can reach
// from there, up to the transaction, runs the transaction, and fills lostDB with the rows that
// it made disappear.
func (r *recovery) lostFromDump(at int, t transaction, tables, load []string) error {
	if err := r.exec("DROP DATABASE IF EXISTS "+schemaDB, "DROP DATABASE IF EXISTS "+lostDB, "DROP DATABASE IF EXISTS "+quote(r.opts.DB)); err != nil {
		return err
	}
	if r.opts.Whole {
		load = nil
	}
	// The tables, a copy of them, and the binary logs.
	if err := r.needDisk(2*r.liveSize(load) + 2*replayBatch); err != nil {
		return err
	}
	loaded, err := r.rebuild(stopPoint{log: at, pos: t.start, until: t.time}, tables, load, true)
	if err != nil {
		return err
	}
	// The foreign keys as they were at the time. Some tables may have been created since.
	if tables, err = r.withCascades(r.opts.DB, tables); err != nil {
		return err
	}
	if tables, err = r.strings("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' AND FIND_IN_SET(TABLE_NAME, ?)", r.opts.DB, strings.Join(tables, ",")); err != nil {
		return err
	}
	if !r.opts.Whole {
		for _, name := range tables {
			if !slices.Contains(loaded, name) {
				return errors.New("the DELETE also reached " + name + " through a foreign key that neither the dump nor the live server has; use -whole-dump")
			}
		}
	}
	for i := range tables {
		nulled, err := r.strings("SELECT TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND REFERENCED_TABLE_NAME = ? AND DELETE_RULE = 'SET NULL'", r.opts.DB, tables[i])
		if err != nil {
			return err
		}
		for _, child := range nulled {
			logger.Warn(child + " refers to " + tables[i] + " with ON DELETE SET NULL; references that were set to NULL are not brought back")
		}
	}
	if err := r.exec("CREATE DATABASE "+beforeDB, "CREATE DATABASE "+lostDB); err != nil {
		return err
	}
	columns := map[string]string{}
	stored := " AND COALESCE(GENERATION_EXPRESSION, '') = ''"
	if hasMySQLTools() && r.version < 50700 { // no generated columns
		stored = ""
	}
	for _, name := range tables {
		list, err := r.strings("SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"+stored+" ORDER BY ORDINAL_POSITION", r.opts.DB, name)
		if err != nil {
			return err
		}
		for i := range list {
			list[i] = quote(list[i])
		}
		columns[name] = strings.Join(list, ", ")
		live, before := quote(r.opts.DB)+"."+quote(name), beforeDB+"."+quote(name)
		if err := r.exec("CREATE TABLE "+before+" LIKE "+live, "INSERT INTO "+before+" ("+columns[name]+") SELECT "+columns[name]+" FROM "+live); err != nil {
			return err
		}
	}
	if err := r.replay(logFilter{only: loaded}, at, at, t.start, t.end); err != nil {
		return err
	}
	for _, name := range tables {
		key, err := r.primaryKey(r.opts.DB, name)
		if err != nil {
			return err
		}
		live, before, lost := quote(r.opts.DB)+"."+quote(name), beforeDB+"."+quote(name), lostDB+"."+quote(name)
		if err := r.exec("CREATE TABLE "+lost+" LIKE "+live,
			"INSERT INTO "+lost+" ("+columns[name]+") SELECT "+columns[name]+" FROM "+before+" AS b WHERE NOT EXISTS (SELECT 1 FROM "+live+" AS a WHERE "+
				strings.Join(mapEach(key, func(c string) string { return "a." + quote(c) + " = b." + quote(c) }), " AND ")+")"); err != nil {
			return err
		}
	}
	return nil
}

func mapEach(list []string, f func(string) string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = f(s)
	}
	return out
}

func (r *recovery) primaryKey(db, table string) ([]string, error) {
	key, err := r.strings("SELECT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX", db, table)
	if err == nil && len(key) == 0 {
		err = errors.New(table + " has no primary key, so its deleted rows can't be told apart from existing ones; recover it with the restore command")
	}
	return key, err
}

// tablesParentsFirst lists the tables of db so that each comes after those its foreign keys refer to.
func (r *recovery) tablesParentsFirst(db string) ([]string, error) {
	tables, err := r.strings("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? ORDER BY 1", db)
	if err != nil {
		return nil, err
	}
	refs, err := r.references()
	if err != nil {
		return nil, err
	}
	return parentsFirst(tables, refs), nil
}

// references lists the foreign keys as "child/parent".
func (r *recovery) references() ([]string, error) {
	return r.strings("SELECT DISTINCT CONCAT(TABLE_NAME, '/', REFERENCED_TABLE_NAME) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA IN (?, ?)", r.opts.DB, schemaDB)
}

// circularTables returns those of tables whose foreign keys lead back to themselves.
func (r *recovery) circularTables(tables []string) ([]string, error) {
	refs, err := r.references()
	if err != nil {
		return nil, err
	}
	return circular(tables, refs), nil
}

func circular(tables, refs []string) []string {
	var found []string
	for _, name := range tables {
		reached := []string{name}
		for i := 0; i < len(reached); i++ {
			for _, ref := range refs {
				child, parent, _ := strings.Cut(ref, "/")
				if child != reached[i] {
					continue
				}
				if parent == name && !slices.Contains(found, name) {
					found = append(found, name)
				}
				if !slices.Contains(reached, parent) {
					reached = append(reached, parent)
				}
			}
		}
	}
	return found
}

// parentsFirst orders tables by refs, which are "child/parent". Circular ones keep their order.
func parentsFirst(tables, refs []string) []string {
	var sorted []string
	visiting := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if visiting[name] || !slices.Contains(tables, name) {
			return
		}
		visiting[name] = true
		for _, ref := range refs {
			if child, parent, _ := strings.Cut(ref, "/"); child == name {
				visit(parent)
			}
		}
		sorted = append(sorted, name)
	}
	for _, name := range tables {
		visit(name)
	}
	return sorted
}

// exportRows writes INSERT IGNORE statements of about 1 MB each, every one a transaction
// of its own: a single big one would hold up a Galera cluster. Foreign keys stay checked
// and no tables are locked.
func (r *recovery) exportRows(tables []string, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("SET NAMES utf8mb4;\nSET time_zone = '+00:00';\nSET sql_mode = 'NO_AUTO_VALUE_ON_ZERO';\nSET foreign_key_checks = 1;\n"); err != nil {
		return err
	}
	for _, name := range tables {
		cmd := r.localDump("--compact", "--no-create-info", "--skip-triggers", "--insert-ignore", "--complete-insert",
			"--hex-blob", "--order-by-primary", "--skip-no-autocommit", "--net-buffer-length=1M", lostDB, name)
		cmd.Stdout = f
		if err := run(cmd); err != nil {
			return err
		}
	}
	return f.Close()
}

func insertTriggers(db string, tables []string) ([]string, error) {
	live, err := openLive()
	if err != nil {
		return nil, err
	}
	defer func() { _ = live.Close() }()
	rows, err := live.Query("SELECT EVENT_OBJECT_TABLE, TRIGGER_NAME FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_MANIPULATION = 'INSERT'", db)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var found []string
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			return nil, err
		}
		if slices.Contains(tables, table) {
			found = append(found, table+"."+name)
		}
	}
	return found, rows.Err()
}

var (
	insertInto   = regexp.MustCompile("^INSERT +IGNORE INTO `((?:[^`]|``)+)`")
	rowsAffected = regexp.MustCompile(`^Query OK, (\d+) rows? affected`)
)

// applyRows runs the exported statements on the live server and counts the rows inserted per table.
func (r *recovery) applyRows(opts UndeleteOptions) (map[string]int, error) {
	inserted := map[string]int{}
	f, err := os.Open(opts.Out)
	if err != nil {
		return inserted, err
	}
	defer func() { _ = f.Close() }()
	// -vv makes the client print each statement and its result.
	cmd := r.live(opts.User, "mariadb", "-vv", "--unbuffered", "--max-allowed-packet=1G", opts.DB)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = f, &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return inserted, err
	}
	if err := cmd.Start(); err != nil {
		return inserted, err
	}
	table := ""
	scanErr := eachLine(stdout, func(line string) bool {
		if m := insertInto.FindStringSubmatch(line); m != nil {
			table = strings.ReplaceAll(m[1], "``", "`")
		} else if m := rowsAffected.FindStringSubmatch(line); m != nil && table != "" {
			n, _ := strconv.Atoi(m[1])
			inserted[table] += n
		}
		return true
	})
	if err := cmd.Wait(); err != nil {
		return inserted, commandError(cmd, err, &stderr)
	}
	return inserted, scanErr
}

// --- rebuilding the database at a point in time ---

// stopPoint is where a rebuild ends: at a position in r.logs[log], or at a time when pos is 0.
type stopPoint struct {
	log   int
	pos   int64
	until time.Time
}

// rebuild loads the newest dump from before the stop point into the temporary server and
// replays the binary logs from the dump's position up to it. It returns the tables with data.
//
// With load, all other tables stay empty or are missing. It holds the tables that are asked for,
// and those whose foreign keys act on them. The dump can have more such keys than the live
// server, on which load is based; cascade also follows them from tables to others.
func (r *recovery) rebuild(stop stopPoint, tables, load []string, cascade bool) ([]string, error) {
	files, err := listArchive(r.ctx, "")
	if err != nil {
		return nil, err
	}
	if err := r.addLiveDefiners(); err != nil {
		return nil, err
	}
	for {
		loaded, err := r.rebuildFrom(files, stop, tables, load, cascade)
		var bad incompleteDump
		if !errors.As(err, &bad) || r.ctx.Err() != nil {
			return loaded, err
		}
		logger.Warn(err.Error() + "; trying without it")
		files = slices.DeleteFunc(files, func(f archivedFile) bool { return f.key == bad.key })
		if err := r.exec("DROP DATABASE IF EXISTS " + quote(r.opts.DB)); err != nil {
			return nil, err
		}
	}
}

// incompleteDump is the error for a dump without its end, which a failed backup can leave behind.
type incompleteDump struct{ key string }

func (e incompleteDump) Error() string { return e.key + " is incomplete" }

func (r *recovery) rebuildFrom(files []archivedFile, stop stopPoint, tables, load []string, cascade bool) ([]string, error) {
	var err error
	dump, ok := pickDump(files, r.opts.DB, stop.until)
	single := tableDumps(files, r.opts.DB, stop.until)
	if !ok && len(single) == 0 {
		return nil, fmt.Errorf("no dump of %s from before %s", r.opts.DB, stop.until.Format("2006-01-02 15:04:05"))
	}
	var plan *tablePlan
	if len(single) > 0 && newestTableDump(single).After(dump.modified) {
		if plan, err = r.planTables(single, stop, tables, load, cascade); err != nil {
			if !ok || r.ctx.Err() != nil || errors.As(err, new(incompleteDump)) {
				return nil, err
			}
			logger.Warn("Using " + dump.key + ", since the dumps of single tables don't do: " + err.Error())
		}
	}
	create := "CREATE DATABASE " + quote(r.opts.DB)
	if live, err := openLive(); err == nil {
		var charset, collation string
		if live.QueryRow("SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", r.opts.DB).Scan(&charset, &collation) == nil {
			create += " CHARACTER SET " + charset + " COLLATE " + collation
		}
		_ = live.Close()
	}
	if plan != nil {
		if err := r.exec(create); err != nil {
			return nil, err
		}
		loaded, err := r.rebuildFromTables(plan, stop, load == nil)
		if err == nil || len(plan.created) == 0 || !ok || r.ctx.Err() != nil || errors.As(err, new(incompleteDump)) {
			return loaded, err
		}
		logger.Warn("Using " + dump.key + ", since the dumps of single tables don't do: " + err.Error())
		if err := r.exec("DROP DATABASE " + quote(r.opts.DB)); err != nil {
			return nil, err
		}
	}
	var pos binlogPosition
	for {
		if err := r.exec(create); err != nil {
			return nil, err
		}
		if load == nil {
			logger.Info("Loading " + dump.key)
		} else {
			logger.Info("Loading " + strings.Join(load, ", ") + " from " + dump.key)
		}
		if pos, err = r.loadDump(dump, load); err != nil {
			return nil, fmt.Errorf("%s: %w", dump.key, err)
		}
		if load == nil {
			break
		}
		// The dump may have foreign keys that the live tables no longer have.
		if cascade {
			if tables, err = r.withCascades(r.opts.DB, tables); err != nil {
				return nil, err
			}
		}
		all := slices.Clone(load)
		for _, name := range tables {
			if !slices.Contains(all, name) {
				all = append(all, name)
			}
		}
		if all, err = r.withParents(r.opts.DB, all); err != nil {
			return nil, err
		}
		if len(all) == len(load) {
			break
		}
		load = all
		if err := r.exec("DROP DATABASE " + quote(r.opts.DB)); err != nil {
			return nil, err
		}
	}

	first, last, err := logRange(r.logs, pos.file, dump.modified, stop)
	if err != nil {
		return nil, err
	}
	if stop.pos > 0 && first == last && pos.pos >= stop.pos {
		if pos.pos == stop.pos {
			return load, nil
		}
		return nil, fmt.Errorf("%s was taken after the point to recover", dump.key)
	}
	logger.Info(fmt.Sprintf("Replaying %d binary log(s) from %s position %d", last-first+1, pos.file, pos.pos))
	if stop.pos == 0 {
		if stop.pos, err = r.positionAt(r.logs[last], stop.until); err != nil {
			return nil, err
		}
	}
	if load == nil {
		return nil, r.replay(logFilter{}, first, last, pos.pos, stop.pos)
	}
	keys, err := r.dropOuterKeys(load)
	if err != nil {
		return nil, err
	}
	if err := r.replay(logFilter{only: load}, first, last, pos.pos, stop.pos); err != nil {
		return nil, fmt.Errorf("%w; -whole-dump may work, but needs space for the whole database", err)
	}
	return load, r.restoreKeys(keys)
}

// loadDump loads a dump, with the rows of the given tables only if there are any.
func (r *recovery) loadDump(dump archivedFile, tables []string) (binlogPosition, error) {
	var finder positionFinder
	cmd := r.local("mariadb", r.opts.DB)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return finder.found, err
	}
	if err := cmd.Start(); err != nil {
		return finder.found, err
	}
	buffered := bufio.NewWriterSize(stdin, 256<<10)
	filter := &tableFilter{w: buffered, definer: r.addDefiner, keep: func(name string) bool { return tables == nil || slices.Contains(tables, name) }}
	var end dumpEnd
	copyErr := r.unpack(dump.key, io.MultiWriter(&finder, &end, filter))
	if copyErr == nil {
		copyErr = buffered.Flush()
	}
	_ = stdin.Close()
	err = cmd.Wait()
	switch {
	case cutOff(copyErr), copyErr == nil && !bytes.Contains(end.text, []byte("\n-- Dump completed")):
		return finder.found, incompleteDump{dump.key}
	case errors.Is(copyErr, errNoPosition), copyErr == nil && finder.found.file == "":
		return finder.found, errNoPosition
	case err != nil:
		return finder.found, commandError(cmd, err, &stderr)
	}
	return finder.found, copyErr
}

// dumpEnd keeps the last bytes written to it.
type dumpEnd struct{ text []byte }

func (e *dumpEnd) Write(b []byte) (int, error) {
	const keep = 256
	e.text = append(e.text[max(0, len(e.text)-keep):], b[max(0, len(b)-keep):]...)
	return len(b), nil
}

// cutOff tells whether reading failed because a compressed file is empty or lacks its end.
func cutOff(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type binlogPosition struct {
	file string
	pos  int64
}

var (
	errNoPosition = errors.New("the dump holds no binary log position; it was taken without mysql.binlogPosition")
	dumpPosition  = regexp.MustCompile(`(?m)^-- CHANGE (?:MASTER TO MASTER|REPLICATION SOURCE TO SOURCE)_LOG_FILE='([^']+)', (?:MASTER|SOURCE)_LOG_POS=(\d+)`)
)

// positionFinder reads the binary log position from the top of the dump written to it.
type positionFinder struct {
	head  []byte
	found binlogPosition
}

func (p *positionFinder) Write(b []byte) (int, error) {
	if p.found.file != "" {
		return len(b), nil
	}
	p.head = append(p.head, b...)
	if m := dumpPosition.FindSubmatch(p.head); m != nil && bytes.Contains(p.head, append(m[0], ';')) {
		pos, err := strconv.ParseInt(string(m[2]), 10, 64)
		p.found, p.head = binlogPosition{string(m[1]), pos}, nil
		return len(b), err
	}
	if len(p.head) > 64<<10 {
		return 0, errNoPosition
	}
	return len(b), nil
}

const dumpStampPattern = `(\d{4}-\d\d-\d\d-\d{6}|week_\d+|[A-Z][a-z]{2}(-\d+(_\d+)?)?)\.sql\.(gz|7z)`

var dumpStamp = regexp.MustCompile(`^` + dumpStampPattern + `$`)

// pickDump returns the newest dump of db that was complete before the given time.
func pickDump(files []archivedFile, db string, before time.Time) (archivedFile, bool) {
	var best archivedFile
	for _, f := range files {
		stamp, ok := strings.CutPrefix(f.key[strings.LastIndexByte(f.key, '/')+1:], db+"-")
		if ok && dumpStamp.MatchString(stamp) && !strings.HasPrefix(f.key, "Binlog/") && f.modified.Before(before) && f.modified.After(best.modified) {
			best = f
		}
	}
	return best, best.key != ""
}

// logRange returns the first and last index of the logs to replay: from the log named
// first, as it was when the dump was taken, to the one that holds the stop point. It
// fails when a log in between is missing.
func logRange(logs []archivedLog, first string, dumped time.Time, stop stopPoint) (int, int, error) {
	from := -1
	for i, log := range logs {
		if log.name == first && !log.created.After(dumped) {
			from = i
		}
	}
	if from < 0 {
		return 0, 0, errors.New("the archive doesn't hold " + first + ", where the dump starts; was the dump taken from another server?")
	}
	to := stop.log
	if stop.pos == 0 {
		for i, log := range logs {
			if !log.created.After(stop.until) {
				to = i
			}
		}
	}
	if to < from {
		return 0, 0, errors.New("the dump was taken after the point to recover")
	}
	for i := from + 1; i <= to; i++ {
		prevBase, prev, err := splitBinlogName(logs[i-1].name)
		if err != nil {
			return 0, 0, err
		}
		base, seq, err := splitBinlogName(logs[i].name)
		if err != nil {
			return 0, 0, err
		}
		if base != prevBase || seq != prev+1 {
			return 0, 0, fmt.Errorf("binary logs between %s and %s are missing from the archive", logs[i-1].name, logs[i].name)
		}
	}
	return from, to, nil
}

// --- reading binary logs ---

type tableChange struct {
	deletes, updates, inserts int
	columns                   int // in the deleted row with the fewest of them
}

type transaction struct {
	gtid       string
	time       time.Time
	start, end int64 // positions in its binary log
	log        int   // index of that log, set by FindDeletes only
	ddl        bool
	undecided  bool   // no statement was read yet that tells whether it is ddl
	db         string // of a ddl statement
	statement  string
	changes    map[string]tableChange // by "db.table"
}

// tables lists the tables of db with deleted rows.
func (t transaction) tables(db string) []string {
	var names []string
	for name, c := range t.changes {
		if table, ok := strings.CutPrefix(name, db+"."); ok && c.deletes > 0 {
			names = append(names, table)
		}
	}
	slices.Sort(names)
	return names
}

func (t transaction) deleted(db, table string) int {
	n := 0
	for _, name := range t.tables(db) {
		if table == "" || name == table {
			n += t.changes[db+"."+name].deletes
		}
	}
	return n
}

// statementLimit is about how much of a statement is kept.
const statementLimit = 200

var dropStatement = regexp.MustCompile(`(?is)^(DROP\s+(TABLE|DATABASE|SCHEMA)|TRUNCATE|ALTER\s+TABLE.*\s(DROP|TRUNCATE)\s)`)

func (t transaction) drops(db, table string) bool {
	return t.ddl && dropStatement.MatchString(t.statement) && (t.db == db || strings.Contains(t.statement, db)) && strings.Contains(t.statement, table)
}

// findTransaction looks for a GTID, newest log first, and returns the index of its log.
func (r *recovery) findTransaction(gtid string) (int, transaction, error) {
	var found transaction
	for i := len(r.logs) - 1; i >= 0; i-- {
		path, err := r.fetchLog(r.logs[i])
		if err != nil {
			return 0, found, err
		}
		err = r.scanLog(path, func(t transaction) bool {
			if t.gtid == gtid {
				found = t
			}
			return found.gtid == ""
		})
		if err != nil {
			return 0, found, err
		}
		if found.gtid != "" {
			return i, found, nil
		}
		_ = os.Remove(path)
	}
	return 0, found, errors.New(gtid + " is not in the archived binary logs of " + r.opts.Server)
}

func (r *recovery) scanLog(path string, each func(transaction) bool) error {
	args := []string{"--no-defaults", "--base64-output=decode-rows", "-v", path}
	if hasMySQLTools() {
		args = append(args, "-v") // for the statements that binlog_rows_query_log_events adds
	}
	cmd := r.background("mariadb-binlog", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stopped, err := parseBinlog(stdout, func(t transaction) bool {
		if t.gtid == anonymous {
			t.gtid = filepath.Base(path) + ":" + strconv.FormatInt(t.start, 10)
		}
		return each(t)
	})
	if stopped || err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	if err := cmd.Wait(); err != nil {
		return commandError(cmd, err, &stderr)
	}
	return nil
}

var (
	binlogEvent = regexp.MustCompile(`^#(\d{6} +\d+:\d\d:\d\d) server id \d+ +end_log_pos (\d+) (?:CRC32 0x[0-9a-f]+ )?\s*(.*)`)
	rowChange   = regexp.MustCompile("^### (DELETE FROM|UPDATE|INSERT INTO) `((?:[^`]|``)+)`\\.`((?:[^`]|``)+)`")
	useDatabase = regexp.MustCompile("^use `((?:[^`]|``)+)`")
	mysqlGTID   = regexp.MustCompile(`^SET @@SESSION\.GTID_NEXT= '([^']+)'`)
)

// anonymous is what MySQL without gtid_mode has for a GTID.
const anonymous = "ANONYMOUS"

// parseBinlog reads the output of mariadb-binlog -v or mysqlbinlog -vv and calls each for every
// transaction, until that returns false. It reports whether that happened.
func parseBinlog(in io.Reader, each func(transaction) bool) (bool, error) {
	var t transaction
	var at int64
	var db string
	stopped, rowsQuery := false, false
	// MySQL before 5.7 without GTIDs marks no start of a transaction: there it is the first
	// event after the end of the one before, which is a COMMIT or a single DDL statement.
	marked, ended, queried, newStatement := false, false, false, false
	deletedFrom, columns := "", 0 // the deleted row being read
	endRow := func() {
		if deletedFrom != "" {
			c := t.changes[deletedFrom]
			if c.columns == 0 || columns < c.columns {
				c.columns = columns
			}
			t.changes[deletedFrom] = c
		}
		deletedFrom, columns = "", 0
	}
	flush := func() bool {
		endRow()
		done := t
		t = transaction{}
		stopped = done.gtid != "" && !each(done)
		return !stopped
	}
	begin := func(date, gtid string) {
		when, err := time.ParseInLocation("060102 15:04:05", strings.Join(strings.Fields(date), " "), time.Local)
		if err != nil {
			return
		}
		t = transaction{gtid: gtid, undecided: gtid == anonymous, time: when, start: at, db: db, changes: map[string]tableChange{}}
		ended, queried = false, false
	}
	unquote := func(s string) string { return strings.ReplaceAll(s, "``", "`") }
	err := eachLine(in, func(line string) bool {
		if deletedFrom != "" && strings.HasPrefix(line, "###   @") {
			columns++
			return true
		}
		if pos, ok := strings.CutPrefix(line, "# at "); ok {
			endRow()
			at, _ = strconv.ParseInt(pos, 10, 64)
			rowsQuery = false
			return true
		}
		if m := binlogEvent.FindStringSubmatch(line); m != nil {
			kind := m[3]
			switch {
			case strings.HasPrefix(kind, "GTID "), strings.HasPrefix(kind, "GTID\t"), strings.HasPrefix(kind, "Anonymous_GTID"):
				if !flush() {
					return false
				}
				marked = true
				if gtid, ok := strings.CutPrefix(kind, "GTID "); ok && !strings.HasPrefix(gtid, "[") {
					begin(m[1], strings.Fields(gtid)[0])
					t.ddl = strings.Contains(kind, " ddl")
				} else {
					begin(m[1], anonymous) // MySQL: more in the lines that follow
				}
			case strings.HasPrefix(kind, "Rotate"), strings.HasPrefix(kind, "Stop"):
				return flush()
			case marked:
			case strings.HasPrefix(kind, "Query"), strings.HasPrefix(kind, "Intvar"), strings.HasPrefix(kind, "Rand"), strings.HasPrefix(kind, "User_var"):
				if t.gtid == "" || ended || t.undecided && queried {
					if !flush() {
						return false
					}
					begin(m[1], anonymous)
				}
				newStatement = strings.HasPrefix(kind, "Query")
				queried = queried || newStatement
			case strings.HasPrefix(kind, "Xid"):
				ended = true
			}
			rowsQuery = strings.HasPrefix(kind, "Rows_query")
			end, _ := strconv.ParseInt(m[2], 10, 64)
			t.end = max(t.end, end) // events in a compressed MySQL transaction have none
			return true
		}
		if m := mysqlGTID.FindStringSubmatch(line); m != nil && t.undecided {
			t.gtid = m[1]
			return true
		}
		if m := useDatabase.FindStringSubmatch(line); m != nil {
			db = unquote(m[1])
			t.db = db
			return true
		}
		if m := rowChange.FindStringSubmatch(line); m != nil && t.gtid != "" {
			endRow()
			name := unquote(m[2]) + "." + unquote(m[3])
			if m[1] == "DELETE FROM" {
				deletedFrom = name
			}
			c := t.changes[name]
			switch m[1] {
			case "DELETE FROM":
				c.deletes++
			case "UPDATE":
				c.updates++
			default:
				c.inserts++
			}
			t.changes[name] = c
			return true
		}
		isStatement := line != "" && line[0] != '#' && !strings.HasPrefix(line, "/*!") && !strings.HasPrefix(line, "/*M!") && !strings.HasPrefix(line, "SET ") && !strings.HasPrefix(line, "DELIMITER")
		if isStatement && newStatement {
			newStatement = false
			ended = t.undecided && line != "BEGIN" || !t.undecided && (line == "COMMIT" || line == "ROLLBACK")
		}
		if len(t.statement) < statementLimit {
			if text, ok := strings.CutPrefix(line, "#Q> "); ok {
				t.statement = strings.TrimSpace(t.statement + " " + strings.TrimSpace(text))
			} else if text, ok := strings.CutPrefix(line, "# "); ok && rowsQuery {
				t.statement = strings.TrimSpace(t.statement + " " + strings.TrimSpace(text))
			} else if (t.ddl || t.undecided) && isStatement {
				if t.undecided {
					t.undecided, t.ddl = false, line != "BEGIN"
				}
				if t.ddl {
					t.statement = strings.TrimSpace(t.statement + " " + line)
				}
			}
		}
		return true
	})
	if err == nil && !stopped {
		flush()
	}
	return stopped, err
}

// eachLine calls f with each line, cut off at 64 KB: rows and statements can be far longer.
func eachLine(in io.Reader, f func(string) bool) error {
	br := bufio.NewReaderSize(in, 64<<10)
	for {
		line, more, err := br.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		keep := f(string(line))
		for more && err == nil {
			_, more, err = br.ReadLine()
		}
		if !keep {
			return nil
		}
	}
}
