package handlers

import (
	"errors"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type chartRequestWindow struct {
	from, to time.Time
	width    time.Duration
	absolute bool
}

func parseChartWindow(c echo.Context) (chartRequestWindow, error) {
	query := c.QueryParams()
	if !query.Has("from") && !query.Has("to") {
		hours := parseHeartbeatHours(c)
		from, to := heartbeatWindow(hours)
		return chartRequestWindow{from: from, to: to, width: services.BucketDurationForRange(hours)}, nil
	}
	if query.Has("hours") || len(query["from"]) != 1 || len(query["to"]) != 1 {
		return chartRequestWindow{}, errors.New("supply one from and one to without hours")
	}
	from, err := time.Parse(time.RFC3339Nano, query.Get("from"))
	if err != nil {
		return chartRequestWindow{}, errors.New("from must be an RFC3339 timestamp with a timezone")
	}
	to, err := time.Parse(time.RFC3339Nano, query.Get("to"))
	if err != nil {
		return chartRequestWindow{}, errors.New("to must be an RFC3339 timestamp with a timezone")
	}
	if from.IsZero() || !from.Before(to) || to.Sub(from) > services.MaxAbsoluteChartWindow {
		return chartRequestWindow{}, errors.New("from must precede to by at most 30 days")
	}
	hours := int((to.Sub(from) + time.Hour - 1) / time.Hour)
	return chartRequestWindow{from: from.UTC(), to: to.UTC(), width: services.BucketDurationForRange(hours), absolute: true}, nil
}

type chartCoverageView struct {
	FirstAt       *string `json:"first_at"`
	LastAt        *string `json:"last_at"`
	RunsTruncated bool    `json:"runs_truncated"`
}

func coverageTime(at *time.Time) *string {
	if at == nil {
		return nil
	}
	value := at.UTC().Format(time.RFC3339Nano)
	return &value
}
