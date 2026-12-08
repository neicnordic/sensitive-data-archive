package reader

import (
	"context"
	"errors"
	"io"

	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"go.opentelemetry.io/otel/attribute"
)

func (reader *Reader) NewFileReadSeeker(ctx context.Context, location, filePath string) (io.ReadSeekCloser, error) {
	ctx, span := observability.StartSpan(ctx, "storage.posix.reader.NewFileReadSeeker",
		attribute.String("location", location),
		attribute.String("filePath", filePath),
	)

	r, err := reader.NewFileReader(ctx, location, filePath)
	if err != nil {
		span.End()

		return nil, err
	}

	seeker, ok := r.(*tracedReadSeekCloser)
	if !ok {
		span.End()

		return nil, errors.New("unexpected error: could not cast io.ReadCloser to io.ReadSeekCloser")
	}
	// end span from NewFileReader to avoid leaking span, and override with NewFileReadSeeker
	seeker.span.End()

	seeker.span = span

	return seeker, nil
}
