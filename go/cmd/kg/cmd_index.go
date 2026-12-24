package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

const (
	indexExitFailed  = 1
	indexExitMissing = 2
	indexExitBehind  = 3
)

func init() {
	RegisterSubcommand("index", newIndexCmd)
}

func newIndexCmd(opts *RootOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Build, incrementally update, and inspect vault.db retrieval & link index",
	}
	cmd.AddCommand(
		newIndexUpdateCmd(opts),
		newIndexRebuildCmd(opts),
		newIndexStatusCmd(opts),
	)
	return cmd
}

func newIndexUpdateCmd(opts *RootOptions) *cobra.Command {
	var (
		model    string
		autoloop bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Incrementally update changed/added/deleted markdown entries and artifacts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runIndexAction(cmd, opts, "update", "", model, autoloop, asJSON || opts.JSON)
		},
	}
	cmd.Flags().StringVar(&model, "model", "", "Embedding model name (defaults to manifest or BAAI/bge-m3)")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop receipt format")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON output")
	return cmd
}

func newIndexRebuildCmd(opts *RootOptions) *cobra.Command {
	var (
		granularity string
		model       string
		autoloop    bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "rebuild",
		Short: "Drop and rebuild the entire vault.db retrieval and entry_links index",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runIndexAction(cmd, opts, "rebuild", granularity, model, autoloop, asJSON || opts.JSON)
		},
	}
	cmd.Flags().StringVar(&granularity, "granularity", "entry", "Chunking granularity: entry or section")
	cmd.Flags().StringVar(&model, "model", "", "Embedding model name (default BAAI/bge-m3)")
	cmd.Flags().BoolVar(&autoloop, "autoloop", false, "Emit agent-autoloop receipt format")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON output")
	return cmd
}

func newIndexStatusCmd(opts *RootOptions) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect index status, last run, and pending vault changes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			vaultRoot, err := core.DiscoverVault(opts.Vault)
			if err != nil {
				return err
			}
			ix := retrieval.NewIndexer(vaultRoot, nil)
			status, err := ix.Status()
			if err != nil {
				status = map[string]any{}
			}
			code := 0
			pend, pErr := ix.Pending(nil)
			if pErr != nil {
				status["error"] = map[string]any{
					"code":    "index_missing",
					"message": pErr.Error(),
				}
				code = indexExitMissing
			} else {
				status["pending"] = map[string]int{
					"added":    len(pend.Added),
					"modified": len(pend.Modified),
					"deleted":  len(pend.Deleted),
				}
				okVal, hasOK := status["ok"].(bool)
				if pend.Count() > 0 || (hasOK && !okVal) {
					code = indexExitBehind
				}
			}
			if asJSON || opts.JSON {
				raw, _ := json.Marshal(status)
				fmt.Fprintln(cmd.OutOrStdout(), string(raw))
			} else {
				for _, key := range []string{"ok", "backend", "last_success", "last_attempt", "model", "granularity", "entries", "files", "pending", "error"} {
					if val, ok := status[key]; ok {
						fmt.Fprintf(cmd.OutOrStdout(), "%-13s %v\n", key, val)
					}
				}
			}
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit JSON output")
	return cmd
}

func runIndexAction(cmd *cobra.Command, opts *RootOptions, action, granularity, model string, autoloop, asJSON bool) error {
	vaultRoot, err := core.DiscoverVault(opts.Vault)
	if err != nil {
		return err
	}
	ix := retrieval.NewIndexer(vaultRoot, nil)
	progress := func(msg string) {
		if !autoloop && !asJSON {
			fmt.Fprintln(cmd.ErrOrStderr(), msg)
		}
	}

	var (
		report *retrieval.UpdateReport
		runErr error
	)
	effectiveModel := model
	if action == "rebuild" {
		if effectiveModel == "" {
			effectiveModel = retrieval.EffectiveEmbedModel()
		}
		report, runErr = ix.Rebuild(cmd.Context(), retrieval.IndexOptions{
			Model:       effectiveModel,
			Granularity: granularity,
			Progress:    progress,
		})
	} else {
		if effectiveModel == "" {
			if m, mErr := ix.Manifest(); mErr == nil && m != nil && m.Model != "" {
				effectiveModel = m.Model
			} else {
				effectiveModel = retrieval.EffectiveEmbedModel()
			}
		}
		report, runErr = ix.Update(cmd.Context(), retrieval.IndexOptions{
			Model:       effectiveModel,
			Granularity: granularity,
			Progress:    progress,
		})
	}

	changes, storeErr := retrieval.RecordIndexBuild(cmd.Context(), vaultRoot, action, effectiveModel, report, runErr, time.Now().Unix())
	storeErrStr := ""
	if storeErr != nil {
		storeErrStr = "写状态库失败：" + storeErr.Error()
	}

	verb := "更新"
	if action == "rebuild" {
		verb = "重建"
	}

	if autoloop {
		var line string
		if runErr == nil && report != nil {
			line = fmt.Sprintf(
				"索引%s完成：新增 %d、修改 %d、删除 %d，现有 %d 个条目，用时 %.1fs",
				verb, report.Added, report.Modified, report.Deleted, report.Entries, report.Seconds,
			)
			if len(report.Errors) > 0 {
				line += fmt.Sprintf("；%d 个文件或工件读不了", len(report.Errors))
			}
		} else {
			code := "index_failed"
			if errors.Is(runErr, retrieval.ErrIndexMissing) {
				code = "index_missing"
			}
			msg := runErr.Error()
			if len(msg) > 200 {
				msg = msg[:200]
			}
			line = fmt.Sprintf("索引%s失败（%s）：%s", verb, code, msg)
		}
		if storeErr == nil {
			opened, closed := 0, 0
			for _, c := range changes {
				if c.Action == "open" {
					opened++
				} else if c.Action == "close" {
					closed++
				}
			}
			line += fmt.Sprintf("；事故 新开 %d、关闭 %d", opened, closed)
		} else {
			line += "；" + storeErrStr
		}

		events := make([]map[string]string, 0, len(changes))
		for _, c := range changes {
			evVerb := "opened"
			prefix := "出事"
			if c.Action == "close" {
				evVerb = "closed"
				prefix = "恢复"
			}
			events = append(events, map[string]string{
				"id":      fmt.Sprintf("plane-incident-%d-%s", c.IncidentID, evVerb),
				"type":    "plane.incident." + evVerb,
				"subject": c.ResourceID,
				"summary": strings.TrimSpace(fmt.Sprintf("%s：%s %s", prefix, c.ResourceID, c.Summary)),
			})
		}

		if len(events) == 0 {
			if !strings.HasPrefix(line, "没事可做") {
				line = "没事可做：" + line
			}
			fmt.Fprintln(cmd.OutOrStdout(), line)
		} else {
			rawEv, _ := json.Marshal(map[string]any{"events": events})
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n\n```agent-autoloop\n%s\n```\n", line, string(rawEv))
		}
		if storeErr != nil && runErr != nil {
			return runErr
		}
		return nil
	}

	if runErr != nil {
		if asJSON {
			code := "index_failed"
			if errors.Is(runErr, retrieval.ErrIndexMissing) {
				code = "index_missing"
			}
			raw, _ := json.Marshal(map[string]any{
				"ok":    false,
				"error": map[string]string{"code": code, "message": runErr.Error()},
			})
			fmt.Fprintln(cmd.OutOrStdout(), string(raw))
		} else {
			fmt.Fprintf(cmd.ErrOrStderr(), "索引%s失败：%v\n状态已写入 %s\n", verb, runErr, ix.StatusPath)
			if storeErrStr != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), storeErrStr)
			}
		}
		if errors.Is(runErr, retrieval.ErrIndexMissing) {
			os.Exit(indexExitMissing)
		}
		os.Exit(indexExitFailed)
	}

	if asJSON {
		raw, _ := json.Marshal(map[string]any{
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
			"seconds":            report.Seconds,
			"embed_seconds":      report.EmbedSeconds,
			"artifacts_added":    report.ArtifactsAdded,
			"artifacts_modified": report.ArtifactsModified,
			"artifacts_deleted":  report.ArtifactsDeleted,
			"artifacts":          report.Artifacts,
			"errors":             report.Errors,
		})
		fmt.Fprintln(cmd.OutOrStdout(), string(raw))
		return nil
	}

	fmt.Fprintf(
		cmd.OutOrStdout(),
		"索引%s完成：新增 %d、修改 %d、删除 %d、仅时间变化 %d、无 id 跳过 %d；写入 %d 块，现有 %d 个条目 / %d 块 / %d 条链接，用时 %.1fs（向量 %.1fs）\n",
		verb, report.Added, report.Modified, report.Deleted, report.Touched, report.Skipped,
		report.ChunksWritten, report.Entries, report.Chunks, report.Links, report.Seconds, report.EmbedSeconds,
	)
	fmt.Fprintf(
		cmd.OutOrStdout(),
		"工件：现有 %d 个；新增 %d、修改 %d、删除 %d\n",
		report.Artifacts, report.ArtifactsAdded, report.ArtifactsModified, report.ArtifactsDeleted,
	)
	for _, e := range report.Errors {
		fmt.Fprintf(cmd.ErrOrStderr(), "注意：%s\n", e)
	}
	if storeErrStr != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), storeErrStr)
	}
	return nil
}
