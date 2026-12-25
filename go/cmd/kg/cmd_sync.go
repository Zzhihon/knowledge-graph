package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

func init() {
	RegisterSubcommand("sync", newSyncCmd)
}

func newSyncCmd(opts *RootOptions) *cobra.Command {
	var (
		full        bool
		model       string
		granularity string
		asJSON      bool
	)

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Incrementally sync vault markdown entries and entry_links into vault.db",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}

			emitJSON := asJSON || opts.JSON
			ix := retrieval.NewIndexer(vaultRoot, nil)
			progress := func(msg string) {
				if !emitJSON {
					fmt.Fprintln(cmd.ErrOrStderr(), msg)
				}
			}

			var report *retrieval.UpdateReport
			if full {
				effectiveModel := model
				if effectiveModel == "" {
					effectiveModel = retrieval.EffectiveEmbedModel()
				}
				report, err = ix.Rebuild(cmd.Context(), retrieval.IndexOptions{
					Model:       effectiveModel,
					Granularity: granularity,
					Progress:    progress,
				})
			} else {
				effectiveModel := model
				if effectiveModel == "" {
					if m, mErr := ix.Manifest(); mErr == nil && m != nil && m.Model != "" {
						effectiveModel = m.Model
					} else {
						effectiveModel = retrieval.EffectiveEmbedModel()
					}
				}
				report, err = ix.Update(cmd.Context(), retrieval.IndexOptions{
					Model:       effectiveModel,
					Granularity: granularity,
					Progress:    progress,
				})
				// First sync on a fresh vault auto-initializes via Rebuild (matching legacy `kg sync`).
				if err != nil && errors.Is(err, retrieval.ErrIndexMissing) {
					report, err = ix.Rebuild(cmd.Context(), retrieval.IndexOptions{
						Model:       effectiveModel,
						Granularity: granularity,
						Progress:    progress,
					})
				}
			}
			if err != nil {
				return err
			}

			if emitJSON {
				payload := map[string]any{
					"ok":                 true,
					"mode":               report.Mode,
					"added":              report.Added,
					"modified":           report.Modified,
					"deleted":            report.Deleted,
					"touched":            report.Touched,
					"skipped":            report.Skipped,
					"chunks_written":     report.ChunksWritten,
					"entries":            report.Entries,
					"chunks":             report.Chunks,
					"links":              report.Links,
					"artifacts":          report.Artifacts,
					"artifacts_added":    report.ArtifactsAdded,
					"artifacts_modified": report.ArtifactsModified,
					"artifacts_deleted":  report.ArtifactsDeleted,
					"seconds":            report.Seconds,
					"embed_seconds":      report.EmbedSeconds,
					"errors":             report.Errors,
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				return enc.Encode(payload)
			}

			out := cmd.OutOrStdout()
			if !full && report.Mode == "update" && report.Added == 0 && report.Modified == 0 && report.Deleted == 0 &&
				report.ArtifactsAdded == 0 && report.ArtifactsModified == 0 && report.ArtifactsDeleted == 0 {
				fmt.Fprintf(out, "所有 %d 个条目与 %d 条链接均为最新，无需操作。\n", report.Entries, report.Links)
				return nil
			}
			label := "增量同步"
			if full || report.Mode == "rebuild" {
				label = "全量同步"
			}
			fmt.Fprintf(
				out,
				"%s完成 (vault.db)：新增 %d、修改 %d、删除 %d；总条目 %d / 总块数 %d / 链接边 %d / 工件 %d，用时 %.1fs\n",
				label, report.Added, report.Modified, report.Deleted,
				report.Entries, report.Chunks, report.Links, report.Artifacts, report.Seconds,
			)
			for _, e := range report.Errors {
				fmt.Fprintf(cmd.ErrOrStderr(), "注意：%s\n", e)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&full, "full", false, "Force a full rebuild of vault.db and entry_links")
	cmd.Flags().StringVar(&model, "model", "", "Embedding model override")
	cmd.Flags().StringVar(&granularity, "granularity", "", "Chunking granularity: entry or section")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	return cmd
}
