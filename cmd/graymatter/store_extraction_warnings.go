package main

import (
	"context"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/configwarnings"
)

func withExtractionWarnings(ctx context.Context, report func([]string)) context.Context {
	return configwarnings.WithExtraction(ctx, report)
}

func reportExtractionWarnings(ctx context.Context, warnings []string) bool {
	return configwarnings.ReportExtraction(ctx, warnings)
}
