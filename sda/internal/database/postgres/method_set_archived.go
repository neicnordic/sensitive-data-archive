package postgres

import (
	"context"
	"database/sql"

	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
)

const (
	setArchivedQuery            = "setArchived"
	setArchivedAddCheckSumQuery = "setArchivedAddCheckSum"
)

func init() {
	queries[setArchivedQuery] = `UPDATE sda.files 
SET archive_location = $1, archive_file_path = $2, archive_file_size = $3 
WHERE id = $4;`

	queries[setArchivedAddCheckSumQuery] = `INSERT INTO sda.checksums(file_id, checksum, type, source)
VALUES($1, $2, upper($3)::sda.checksum_algorithm, upper('UPLOADED')::sda.checksum_source)
ON CONFLICT ON CONSTRAINT unique_checksum DO UPDATE SET checksum = EXCLUDED.checksum;`
}

func (db *pgDb) setArchived(ctx context.Context, tx *sql.Tx, location string, file *database.FileInfo, fileID string) error {
	stmt, err := db.getPreparedStmt(tx, setArchivedQuery)
	if err != nil {
		return err
	}
	addCheckSumStmt, err := db.getPreparedStmt(tx, setArchivedAddCheckSumQuery)
	if err != nil {
		return err
	}

	if _, err := stmt.ExecContext(ctx, location, file.Path, file.Size, fileID); err != nil {
		return parsePQError(err)
	}

	if _, err := addCheckSumStmt.ExecContext(ctx, fileID, file.UploadedChecksum, "SHA256"); err != nil {
		return parsePQError(err)
	}

	return nil
}
