package epm

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"

	_ "modernc.org/sqlite"
)

// OldPeerEPMs reads the EPMs of peers from the file a version before 1.2.36
// kept them in (peer-epm-cid-cache.db), oldest revision first. Remove it with
// the release after.
func OldPeerEPMs(path string) (records [][]byte, err error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT epm_bytes FROM peer_epm_cid_cache ORDER BY revision_seq`)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer rows.Close()
	for rows.Next() {
		var record []byte
		if err := rows.Scan(&record); err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		records = append(records, record)
	}
	return records, rows.Err()
}
