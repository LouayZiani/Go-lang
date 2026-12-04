package task

import (
	"context"
	"fmt"
	"time"

	"contrastchecker/internal/contrast"
)

type Processor interface {
	Process(ctx context.Context, in Input) (Result, error)
}

type WCAGProcessor struct {
	Delay time.Duration
}

func (p WCAGProcessor) Process(ctx context.Context, in Input) (Result, error) {
	if err := wait(ctx, p.Delay); err != nil {
		return Result{}, err
	}

	fg, err := contrast.ParseHex(in.Foreground)
	if err != nil {
		return Result{}, fmt.Errorf("foreground: %w", err)
	}
	bg, err := contrast.ParseHex(in.Background)
	if err != nil {
		return Result{}, fmt.Errorf("background: %w", err)
	}

	ratio := contrast.Ratio(fg, bg)
	large := contrast.IsLargeText(in.PointSize, in.Bold)
	aa, aaa := contrast.Thresholds(large)

	res := Result{
		Ratio:     ratio,
		LargeText: large,
		PassAA:    ratio >= aa,
		PassAAA:   ratio >= aaa,
	}
	switch {
	case res.PassAAA:
		res.Level = LevelAAA
	case res.PassAA:
		res.Level = LevelAA
	default:
		res.Level = LevelFail
	}
	return res, nil
}

func wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
