package cli

import (
	"context"
	"io"

	"github.com/xenos76/errant/internal/builder"
	"github.com/xenos76/errant/internal/cache"
	"github.com/xenos76/errant/internal/provisioner"
	"github.com/xenos76/errant/internal/pulumi"
	"github.com/xenos76/errant/internal/tui"
)

func runWithTUI(ctx context.Context, title string, tasks []string, fn func(r *tui.Runner) error) error {
	return runWithTUIWriters(ctx, nil, nil, title, tasks, fn)
}

func runWithTUIWriters(
	ctx context.Context,
	out, errOut io.Writer,
	title string,
	tasks []string,
	fn func(r *tui.Runner) error,
) error {
	r := tui.NewRunner(title, tasks, tui.Options{
		Plain: plainOutput,
		Out:   out,
		Err:   errOut,
	})

	if !r.IsPlain() {
		restore := bindRunnerOutputs(r)
		defer restore()
	}

	return r.Run(ctx, fn)
}

func bindRunnerOutputs(r *tui.Runner) func() {
	w := r.LogWriter()
	restoreProv := provisioner.SetOutput(w, w)
	restoreGolden := builder.SetOutput(w, w)
	restoreCache := cache.SetOutput(w)
	restorePulumi := pulumi.SetDefaultOutput(w, w)

	return func() {
		restorePulumi()
		restoreCache()
		restoreGolden()
		restoreProv()
	}
}
