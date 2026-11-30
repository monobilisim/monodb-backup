package backup

import "errors"

var errOracleWindowsOnly = errors.New("Oracle backups are only supported on Windows")

func getOracleList() []string {
	logger.Error(errOracleWindowsOnly.Error())
	return nil
}

func dumpOracleDB(dbName, dst string) (string, string, error) {
	logger.Error(errOracleWindowsOnly.Error())
	return "", "", errOracleWindowsOnly
}
