package cli

import (
	"errors"
	"fmt"
	"focusd/coreapi"
	"focusd/storage"
	"focusd/ui"
	"os"
)

func runStats() {
	if err := storage.Init(); err != nil {
		ui.PrintError(fmt.Sprintf("Failed to initialize: %v", err))
		os.Exit(1)
	}
	defer storage.Close()

	if warning := daemonFlushWarning(); warning != "" {
		ui.PrintWarn(warning)
	}

	today := storage.Today()
	summary, err := coreapi.GetDailySummary(today)
	if err != nil {
		ui.PrintError(fmt.Sprintf("Failed to read stats: %v", err))
		os.Exit(1)
	}
	if summary.AppCount == 0 {
		ui.PrintInfo("No data recorded yet. Start tracking with 'focusd' command.")
		return
	}

	displayStats(summary)
}

func daemonFlushWarning() string {
	response, err := coreapi.Call(coreapi.Request{Command: "flush"})
	if err == nil {
		return response.TrackingWarning()
	}
	var reply *coreapi.RPCError
	if errors.As(err, &reply) {
		return reply.Error()
	}
	return ""
}

func displayStats(summary *coreapi.DailySummary) {
	header := fmt.Sprintf("Stats: %s", summary.Date)
	ui.PrintSectionHeader(header)

	if summary.AppCount == 0 {
		fmt.Println("  No data recorded for this period.")
		fmt.Println()
		return
	}

	ui.PrintStatus("Total Screen Time", ui.FormatDuration(summary.TotalAppTime), false)
	ui.PrintStatus("Apps Used", fmt.Sprintf("%d", summary.AppCount), false)
	fmt.Println()

	ui.PrintSectionHeader("Top Apps")
	if len(summary.TopApps) == 0 {
		fmt.Println("  No app data recorded.")
	} else {
		columns := []ui.TableColumn{
			{Header: "App", Width: 53},
			{Header: "Time", Width: 12},
			{Header: "Visits", Width: 8},
		}
		var rows [][]string
		labels := coreapi.DistinctInstallLabels(summary.TopApps)
		for i, app := range summary.TopApps {
			rows = append(rows, []string{
				ui.TruncateString(labels[i], 53),
				ui.FormatDurationShort(app.TotalDurationSecs),
				fmt.Sprintf("%d", app.OpenCount),
			})
		}
		ui.PrintTable(columns, rows)
	}
	fmt.Println()

	if len(summary.GroupedSites) > 0 {
		ui.PrintSectionHeader("Top Browsing (Grouped)")
		groupStats := make([]storage.AppDailyStat, len(summary.GroupedSites))
		for i, group := range summary.GroupedSites {
			groupStats[i] = storage.AppDailyStat{AppName: group.Category, AppID: group.AppID}
		}
		labels := coreapi.DistinctInstallLabels(groupStats)
		for idx, group := range summary.GroupedSites {
			if len(group.SubEntries) > 1 {
				fmt.Printf("  %s%-40s%s  %s%s%s\n",
					ui.Cyan, ui.TruncateString(labels[idx], 40), ui.Reset,
					ui.Green, ui.FormatDurationShort(group.TotalSecs), ui.Reset)
				for i, sub := range group.SubEntries {
					prefix := "├─"
					if i == len(group.SubEntries)-1 {
						prefix = "└─"
					}
					fmt.Printf("    %s %s%-36s%s  %s\n",
						prefix, ui.Dim, ui.TruncateString(sub.Title, 36), ui.Reset,
						ui.FormatDurationShort(sub.Duration))
				}
			} else {
				fmt.Printf("  %-40s  %s%s%s\n",
					ui.TruncateString(labels[idx], 40),
					ui.Green, ui.FormatDurationShort(group.TotalSecs), ui.Reset)
			}
		}
		fmt.Println()
	} else if len(summary.TopSites) > 0 {
		ui.PrintSectionHeader("Top Sites")
		columns := []ui.TableColumn{
			{Header: "Site", Width: 53},
			{Header: "Time", Width: 12},
			{Header: "Visits", Width: 8},
		}
		var rows [][]string
		labels := coreapi.DistinctInstallLabels(summary.TopSites)
		for i, site := range summary.TopSites {
			rows = append(rows, []string{
				ui.TruncateString(labels[i], 53),
				ui.FormatDurationShort(site.TotalDurationSecs),
				fmt.Sprintf("%d", site.OpenCount),
			})
		}
		ui.PrintTable(columns, rows)
		fmt.Println()
	}
}
