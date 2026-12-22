package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"
)

// operationStartKey is where a statement keeps when it began, in its own
// instance settings.
const operationStartKey = "discobox:operation_start"

// operationMetrics records how long each database operation took, by its
// type and outcome alone: never its SQL, its values or its error's text.
type operationMetrics struct {
	duration metric.Float64Histogram
}

// newOperationMetrics takes the global meter provider as it is now, so
// telemetry is initialized before the database is opened. With none installed
// it records nothing.
func newOperationMetrics() (*operationMetrics, error) {
	duration, err := otel.Meter("github.com/discobox-ai/discobox/server/internal/database").Float64Histogram(
		"discobox.db.operation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("How long a database operation took, its wait for a connection included."),
		metric.WithExplicitBucketBoundaries(0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10),
	)
	if err != nil {
		return nil, fmt.Errorf("create the database operation histogram: %w", err)
	}
	return &operationMetrics{duration: duration}, nil
}

// watch records every statement db runs. A statement that was only built is
// not one: GORM runs the callbacks for a subquery it renders into another
// statement (DryRun), and for a statement whose handle already failed.
func (m *operationMetrics) watch(db *gorm.DB) error {
	return aroundStatements(db, "discobox:operation_metrics",
		func(string) func(*gorm.DB) {
			return func(tx *gorm.DB) {
				if tx.DryRun || tx.Error != nil {
					return
				}
				tx.InstanceSet(operationStartKey, time.Now())
			}
		},
		func(operation string) func(*gorm.DB) {
			return func(tx *gorm.DB) {
				value, _ := tx.InstanceGet(operationStartKey)
				began, ok := value.(time.Time)
				if !ok {
					return
				}
				err := tx.Error
				// A single row's error is kept on the row until it is
				// scanned, not on the statement.
				if row, ok := tx.Statement.Dest.(*sql.Row); ok && err == nil && row != nil {
					err = row.Err()
				}
				m.record(tx.Statement.Context, operation, began, err)
			}
		})
}

func (m *operationMetrics) record(ctx context.Context, operation string, began time.Time, err error) {
	m.duration.Record(ctx, time.Since(began).Seconds(), metric.WithAttributes(
		attribute.String("operation", operation),
		attribute.String("outcome", operationOutcome(ctx, err)),
	))
}

// operationOutcome is ok, canceled or error. Finding no row is an answer, not
// a failure. A caller that went away is told apart from a database that
// failed; one whose deadline passed is not, since a slow database is why.
func operationOutcome(ctx context.Context, err error) string {
	switch {
	case err == nil, errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, sql.ErrNoRows):
		return "ok"
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}
