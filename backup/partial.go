package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"monodb-backup/notify"
)

// Recovery that takes no more disk space than it has to. When only some tables are needed, the
// rest of the database stays empty: the dump is filtered while it is read, and the binary logs
// are handed to the temporary server as relay logs, since replication can leave out tables.
// It also has no limit on the size of a transaction, which piping mariadb-binlog into a client has.

const (
	gb = 1 << 30
	// diskReserve is what recovery leaves free, for a live server on the same disk.
	diskReserve = 2 * gb
	// replayBatch is how much of the unpacked binary logs is on the disk at a time, give or take one.
	replayBatch = gb
)

// needDisk fails when the work directory can't take bytes on top of the reserve.
func (r *recovery) needDisk(bytes int64) error {
	_, _, avail, err := notify.DiskUsage(r.dir)
	if err != nil {
		return err
	}
	if need := uint64(bytes) + diskReserve; avail < need {
		return fmt.Errorf("%s has %.1f GB free, this recovery may need %.1f GB; set mysql.binlogWorkDir to a bigger disk", r.dir, float64(avail)/gb, float64(need)/gb)
	}
	return nil
}

// watchDisk stops the recovery when the estimate was wrong and the disk fills up.
func (r *recovery) watchDisk() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-tick.C:
		}
		if _, _, avail, err := notify.DiskUsage(r.dir); err == nil && avail < diskReserve/2 {
			r.cancel(fmt.Errorf("stopped, because %s has only %.1f GB left; set mysql.binlogWorkDir to a bigger disk", r.dir, float64(avail)/gb))
			return
		}
	}
}

// explain replaces the error of a command that was killed with the reason for that.
func (r *recovery) explain(err error) error {
	if cause := context.Cause(r.ctx); err != nil && cause != nil {
		return cause
	}
	return err
}

// liveSize returns the size of tables of the live database, or of all if there are none.
func (r *recovery) liveSize(tables []string) int64 {
	live, err := openLive()
	if err != nil {
		return 0
	}
	defer func() { _ = live.Close() }()
	var size sql.NullInt64
	if err := live.QueryRow("SELECT CAST(SUM(data_length + index_length) AS SIGNED) FROM information_schema.TABLES WHERE table_schema = ? AND (? = '' OR FIND_IN_SET(table_name, ?))",
		r.opts.DB, strings.Join(tables, ","), strings.Join(tables, ",")).Scan(&size); err != nil {
		logger.Warn("Couldn't read the size of the live tables, so disk space is only watched: " + err.Error())
	}
	return size.Int64
}

// withCascades adds every table that ON DELETE CASCADE can reach from tables, as defined in db.
func (r *recovery) withCascades(db string, tables []string) ([]string, error) {
	tables = slices.Clone(tables)
	for i := 0; i < len(tables); i++ {
		children, err := r.strings("SELECT TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND REFERENCED_TABLE_NAME = ? AND DELETE_RULE = 'CASCADE'", db, tables[i])
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if !slices.Contains(tables, child) {
				tables = append(tables, child)
			}
		}
	}
	return tables, nil
}

// actingRules selects the foreign keys through which a change to the parent changes the child.
// The binary log doesn't hold those changes.
const actingRules = "(DELETE_RULE IN ('CASCADE', 'SET NULL') OR UPDATE_RULE IN ('CASCADE', 'SET NULL'))"

// withParents adds the tables whose foreign keys act on tables, as defined in db. Without them
// a replay would leave rows in place that a cascade removed.
func (r *recovery) withParents(db string, tables []string) ([]string, error) {
	tables = slices.Clone(tables)
	for i := 0; i < len(tables); i++ {
		parents, err := r.strings("SELECT REFERENCED_TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND UNIQUE_CONSTRAINT_SCHEMA = CONSTRAINT_SCHEMA AND TABLE_NAME = ? AND "+actingRules, db, tables[i])
		if err != nil {
			return nil, err
		}
		for _, parent := range parents {
			if !slices.Contains(tables, parent) {
				tables = append(tables, parent)
			}
		}
	}
	return tables, nil
}

// --- the dump ---

// tableFilter passes a dump on without the INSERT statements for the tables that keep refuses.
// It looks for them only where a dump has its rows: routines can hold INSERTs too.
type tableFilter struct {
	w        io.Writer
	keep     func(table string) bool
	definer  func(account string) error // called before a view or routine of the account is passed on
	head     []byte                     // start of the current line, until it is long enough to tell what it is
	passed   bool                       // the head was dealt with, the rest of the line follows it
	refused  bool                       // in the rows of a table that keep refuses
	skipping bool                       // in one of their INSERTs, which can have a line per row
	last     byte                       // of the current line so far
}

const (
	dataOf      = "-- Dumping data for table `"
	longestMark = 512
)

func (f *tableFilter) Write(b []byte) (int, error) {
	total := len(b)
	for len(b) > 0 {
		end := bytes.IndexByte(b, '\n') + 1
		full := end > 0
		if !full {
			end = len(b)
		}
		part := b[:end]
		b = b[end:]
		if !f.passed {
			f.head = append(f.head, part...)
			if !full && len(f.head) < longestMark {
				continue
			}
			part = f.head
			if !f.skipping {
				switch line := string(bytes.TrimRight(part[:min(len(part), longestMark)], "\r\n")); {
				case strings.HasPrefix(line, dataOf):
					f.refused = !f.keep(strings.ReplaceAll(strings.TrimSuffix(line[len(dataOf):], "`"), "``", "`"))
				case strings.HasPrefix(line, "-- "): // the heading of whatever comes next
					f.refused = false
				case f.refused && strings.HasPrefix(line, "INSERT "),
					// The temporary server would skip what the binary logs of the dump's time hold.
					strings.HasPrefix(line, "SET @@GLOBAL.GTID_PURGED"):
					f.skipping = true
				case strings.HasPrefix(line, "/*!"), strings.HasPrefix(line, "CREATE "):
					if m := definedBy.FindStringSubmatch(line); m != nil && f.definer != nil {
						if err := f.definer(m[1]); err != nil {
							return 0, err
						}
					}
				}
			}
			f.passed = true
			f.head = f.head[:0]
		}
		if !f.skipping {
			if _, err := f.w.Write(part); err != nil {
				return 0, err
			}
		}
		if text := bytes.TrimRight(part, "\r\n"); len(text) > 0 {
			f.last = text[len(text)-1]
		}
		if full {
			// Line breaks in values are escaped, so a line that ends in a semicolon ends the statement.
			if f.last == ';' {
				f.skipping = false
			}
			f.passed, f.last = false, 0
		}
	}
	return total, nil
}

var definedBy = regexp.MustCompile("DEFINER=(`(?:[^`]|``)*`@`(?:[^`]|``)*`)")

// addDefiner creates an account of the live server, locked. A view that reads another view can't
// be created without its definer.
func (r *recovery) addDefiner(account string) error {
	if r.definers[account] {
		return nil
	}
	r.definers[account] = true
	if hasMySQLTools() && r.version < 50700 { // GRANT creates it, and only this server's socket leads here
		return r.exec("GRANT ALL ON *.* TO " + account)
	}
	return r.exec("CREATE USER IF NOT EXISTS "+account+" ACCOUNT LOCK", "GRANT ALL ON *.* TO "+account)
}

// addLiveDefiners does that for the views on the live server, some of which only the binary logs may create.
func (r *recovery) addLiveDefiners() error {
	live, err := openLive()
	if err != nil {
		return nil
	}
	defer func() { _ = live.Close() }()
	rows, err := live.Query("SELECT DISTINCT DEFINER FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ? AND DEFINER LIKE '%@%'", r.opts.DB)
	if err != nil { // the live server is gone; the dump has most of them
		return nil
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return err
		}
		at := strings.LastIndexByte(account, '@')
		if err := r.addDefiner(quote(account[:at]) + "@" + quote(account[at+1:])); err != nil {
			return err
		}
	}
	return rows.Err()
}

// --- foreign keys to tables that stay empty ---

type foreignKey struct{ table, name, definition string }

var keyDefinition = regexp.MustCompile("(?m)^\\s*(CONSTRAINT `((?:[^`]|``)+)` FOREIGN KEY .*?),?$")

// dropOuterKeys removes the foreign keys from tables to others, which are empty here.
func (r *recovery) dropOuterKeys(tables []string) ([]foreignKey, error) {
	var dropped []foreignKey
	for _, table := range tables {
		names, err := r.strings("SELECT CONSTRAINT_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ? AND NOT FIND_IN_SET(REFERENCED_TABLE_NAME, ?)",
			r.opts.DB, table, strings.Join(tables, ","))
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			continue
		}
		full := quote(r.opts.DB) + "." + quote(table)
		var same, create string
		if err := r.db.QueryRowContext(r.ctx, "SHOW CREATE TABLE "+full).Scan(&same, &create); err != nil {
			return nil, err
		}
		for _, m := range keyDefinition.FindAllStringSubmatch(create, -1) {
			name := strings.ReplaceAll(m[2], "``", "`")
			if !slices.Contains(names, name) {
				continue
			}
			if err := r.exec("ALTER TABLE " + full + " DROP FOREIGN KEY " + quote(name)); err != nil {
				return nil, err
			}
			dropped = append(dropped, foreignKey{table, name, m[1]})
		}
	}
	return dropped, nil
}

func (r *recovery) restoreKeys(keys []foreignKey) error {
	for _, key := range keys {
		left, err := r.strings("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", r.opts.DB, key.table)
		if err != nil {
			return err
		}
		if len(left) == 0 { // dropped by the binary logs
			continue
		}
		// USE, since the definition names the other table without its database
		if err := r.exec("USE "+quote(r.opts.DB), "SET foreign_key_checks = 0", "ALTER TABLE "+quote(key.table)+" ADD "+key.definition, "SET foreign_key_checks = 1"); err != nil {
			return err
		}
	}
	return nil
}

// --- the binary logs ---

// positionAt returns where the first transaction from the given time on starts in a log, or
// 0 if there is none.
func (r *recovery) positionAt(log archivedLog, until time.Time) (int64, error) {
	path, err := r.fetchLog(log)
	if err != nil {
		return 0, err
	}
	var pos int64
	err = r.scanLog(path, func(t transaction) bool {
		if !t.time.Before(until) {
			pos = t.start
		}
		return pos == 0
	})
	return pos, err
}

// logFilter says which tables of the database to replay: only some, or all except some.
type logFilter struct{ only, except []string }

// replay runs what r.logs[first] to r.logs[last] did to the tables that filter lets through, from
// position start in the first one to position stop in the last one, or to its end when stop is 0.
func (r *recovery) replay(filter logFilter, first, last int, start, stop int64) error {
	for first <= last {
		var paths []string
		var total int64
		next := first
		for ; next <= last && total < replayBatch; next++ {
			path, err := r.fetchLog(r.logs[next])
			if err != nil {
				return err
			}
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			total += info.Size()
			paths = append(paths, path)
		}
		limit := int64(0)
		if next > last {
			limit = stop
		}
		// The server counts in transactions, so the end is that of the last one. Logs without any are left out.
		for len(paths) > 0 {
			end, err := r.lastTransaction(paths[len(paths)-1], limit)
			if err != nil {
				return err
			}
			if end > 0 && (len(paths) > 1 || end > start) {
				if err := r.runRelayLogs(filter, paths, start, end); err != nil {
					return err
				}
				break
			}
			if err := os.Remove(paths[len(paths)-1]); err != nil {
				return err
			}
			paths, limit = paths[:len(paths)-1], 0
		}
		first, start = next, 4
	}
	return nil
}

// lastTransaction returns where the last transaction that starts before limit, if there is a
// limit, ends in a binary log, or 0 if there is none.
func (r *recovery) lastTransaction(path string, limit int64) (int64, error) {
	var end int64
	err := r.scanLog(path, func(t transaction) bool {
		if limit > 0 && t.start >= limit {
			return false
		}
		end = t.end
		r.logsHaveGTIDs = !strings.HasPrefix(t.gtid, filepath.Base(path)+":")
		return true
	})
	return end, err
}

func relayName(i int) string { return fmt.Sprintf("relay.%06d", i+1) }

// runRelayLogs restarts the temporary server with binary logs as its relay logs, and runs them
// from a position in the first one to a position in the last one. They are gone afterwards.
func (r *recovery) runRelayLogs(filter logFilter, paths []string, start, end int64) error {
	if err := r.stopServer(); err != nil {
		return err
	}
	var index strings.Builder
	for i, path := range paths {
		if err := os.Rename(path, filepath.Join(r.dir, "data", relayName(i))); err != nil {
			return err
		}
		index.WriteString("./" + relayName(i) + "\n")
	}
	if err := os.WriteFile(filepath.Join(r.dir, "data", "relay.index"), []byte(index.String()), 0600); err != nil {
		return err
	}
	args := []string{"--relay-log=relay", "--relay-log-index=relay.index", "--relay-log-purge=OFF", "--skip-slave-start",
		"--server-id=4294967295", // events of its own id would be ignored
		// The filters don't cover routines and events. Those of other databases, which don't exist
		// here, fail with: unknown database, routine exists, unknown routine, event exists, unknown event.
		"--slave-skip-errors=1049,1304,1305,1537,1539"}
	wild := strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`)
	for _, table := range filter.only {
		args = append(args, "--replicate-wild-do-table="+wild.Replace(r.opts.DB)+"."+wild.Replace(table))
	}
	if len(filter.only) == 0 {
		args = append(args, "--replicate-wild-do-table="+wild.Replace(r.opts.DB)+".%")
	}
	for _, table := range filter.except { // the server looks at these before the wild ones
		args = append(args, "--replicate-ignore-table="+r.opts.DB+"."+table)
	}
	if err := r.launchServer(args...); err != nil {
		return err
	}

	last := relayName(len(paths) - 1)
	until := " UNTIL RELAY_LOG_FILE='" + last + "', RELAY_LOG_POS=" + strconv.FormatInt(end, 10)
	from := "HOST='none', RELAY_LOG_FILE='" + relayName(0) + "', RELAY_LOG_POS=" + strconv.FormatInt(start, 10)
	change, begin, show, reset := "CHANGE MASTER TO MASTER_"+from+", MASTER_USE_GTID=no", "START SLAVE SQL_THREAD", "SHOW SLAVE STATUS", "RESET SLAVE ALL"
	if hasMySQLTools() {
		change = "CHANGE MASTER TO MASTER_" + from
		if r.version >= 80023 {
			change, begin, show, reset = "CHANGE REPLICATION SOURCE TO SOURCE_"+from, "START REPLICA SQL_THREAD", "SHOW REPLICA STATUS", "RESET REPLICA ALL"
		}
	}
	if err := r.exec(change, begin+until); err != nil {
		return err
	}
	for {
		status, err := r.row(show)
		if err != nil {
			return err
		}
		if status["Slave_SQL_Running"]+status["Replica_SQL_Running"] != "No" {
			select {
			case <-r.ctx.Done():
				return r.ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		if status["Last_SQL_Errno"] != "0" {
			return errors.Join(errors.New("couldn't replay the binary logs: "+status["Last_SQL_Error"]), r.exec(reset))
		}
		file := status["Relay_Log_File"]
		if pos, _ := strconv.ParseInt(status["Relay_Log_Pos"], 10, 64); file < last || file == last && pos < end {
			return fmt.Errorf("replaying the binary logs stopped early, at %s:%d instead of %s:%d", file, pos, last, end)
		}
		if err := r.exec(reset); err != nil || !hasMySQLTools() || !r.logsHaveGTIDs {
			return err
		}
		// A second replay after a dump that turned out unfit would skip what this one ran.
		if r.version >= 80200 {
			return r.exec("RESET BINARY LOGS AND GTIDS")
		}
		return r.exec("RESET MASTER")
	}
}

// row returns the first row of a query by column name.
func (r *recovery) row(query string) (map[string]string, error) {
	rows, err := r.db.QueryContext(r.ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		return nil, errors.Join(errors.New(query+" gave nothing"), rows.Err())
	}
	values, targets := make([]sql.NullString, len(names)), make([]any, len(names))
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, err
	}
	row := map[string]string{}
	for i, name := range names {
		row[name] = values[i].String
	}
	return row, nil
}
