package postgres

import (
	"context"
	"database/sql"

	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
)

const getFileStatusHistoryQuery = "getFileStatusHistory"

func init() {
	queries[getFileStatusHistoryQuery] = `SELECT event, user_id, details, message, started_at
FROM sda.file_event_log 
WHERE file_id = $1`
}

func (db *pgDb) getFileStatusHistory(ctx context.Context, tx *sql.Tx, fileID string) ([]database.FileStatus, error) {
	stmt, err := db.getPreparedStmt(tx, getFileStatusHistoryQuery)
	if err != nil {
		return nil, err
	}

	rows, err := stmt.QueryContext(ctx, fileID)
	if err != nil {
		return nil, parsePQError(err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var fileInfo []database.FileStatus
	for rows.Next() {
		var f database.FileStatus
		if err := rows.Scan(&f.Event, &f.User, &f.Details, &f.Message, &f.CreatedAt); err != nil {
			return nil, parsePQError(err)
		}
		fileInfo = append(fileInfo, f)
	}

	if err := rows.Err(); err != nil {
		return nil, parsePQError(err)
	}

	return fileInfo, nil
}
