package obs

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ProfileChange describes a single OBS profile parameter update.
type ProfileChange struct {
	Category string
	Name     string
	Label    string
	Current  string
	Desired  string
}

// DVRProfileReport captures the inspected state of the active OBS profile and any DVR misconfigurations.
type DVRProfileReport struct {
	ProfileName     string
	CurrentMode     string
	RecType         string
	RecFormat       string
	SplitEnabled    bool
	SplitType       string
	SplitTimeMin    int
	RecordDir       string
	SimpleRecordDir string
	RecEncoder      string
	SplitConfigOK   bool
	Warnings        []string
	Changes         []ProfileChange
}

// WarningSummary returns a single concise warning suitable for heartbeats and UI alerts, or "" when healthy.
func (r DVRProfileReport) WarningSummary() string {
	if len(r.Warnings) == 0 {
		return ""
	}
	return "OBS DVR config issue: " + strings.Join(r.Warnings, "; ") + ". Run stream-cab-daemon.exe configure-obs on the cab PC."
}

// ConfigureDVROptions controls how ConfigureDVRProfile updates the active OBS profile.
type ConfigureDVROptions struct {
	ChunkMinutes     int
	RecordDir        string
	RestartRecording bool
}

// ConfigureDVRResult summarizes the outcome of ConfigureDVRProfile.
type ConfigureDVRResult struct {
	ProfileName        string
	Applied            []ProfileChange
	WasRecording       bool
	RestartedRecording bool
	RequiresOBSRestart bool
}

func displayParamValue(v string) string {
	if strings.TrimSpace(v) == "" {
		return "(unset)"
	}
	return v
}

// InspectDVRProfile inspects the active OBS profile via GetProfileParameter and reports
// any drift warnings or changes needed for continuous MKV DVR recording.
func (c *Client) InspectDVRProfile(ctx context.Context, targetChunkMinutes int, targetRecordDir string) (DVRProfileReport, error) {
	if targetChunkMinutes <= 0 {
		targetChunkMinutes = 5
	}
	targetRecordDir = strings.TrimSpace(targetRecordDir)

	var report DVRProfileReport
	if currentProfile, _, err := c.GetProfileList(ctx); err == nil {
		report.ProfileName = currentProfile
	}

	mode, _, err := c.GetProfileParameter(ctx, "Output", "Mode")
	if err != nil {
		return report, fmt.Errorf("read Output/Mode: %w", err)
	}
	recType, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecType")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecType: %w", err)
	}
	recFormat, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecFormat2")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecFormat2: %w", err)
	}
	splitRaw, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecSplitFile")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecSplitFile: %w", err)
	}
	splitType, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecSplitFileType")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecSplitFileType: %w", err)
	}
	splitTimeRaw, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecSplitFileTime")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecSplitFileTime: %w", err)
	}
	recDir, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecFilePath")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecFilePath: %w", err)
	}
	simpleDir, _, err := c.GetProfileParameter(ctx, "SimpleOutput", "FilePath")
	if err != nil {
		return report, fmt.Errorf("read SimpleOutput/FilePath: %w", err)
	}
	recEncoder, _, err := c.GetProfileParameter(ctx, "AdvOut", "RecEncoder")
	if err != nil {
		return report, fmt.Errorf("read AdvOut/RecEncoder: %w", err)
	}

	report.CurrentMode = strings.TrimSpace(mode)
	report.RecType = strings.TrimSpace(recType)
	report.RecFormat = strings.TrimSpace(recFormat)
	report.SplitEnabled = strings.EqualFold(strings.TrimSpace(splitRaw), "true")
	report.SplitType = strings.TrimSpace(splitType)
	if n, convErr := strconv.Atoi(strings.TrimSpace(splitTimeRaw)); convErr == nil {
		report.SplitTimeMin = n
	}
	report.RecordDir = strings.TrimSpace(recDir)
	report.SimpleRecordDir = strings.TrimSpace(simpleDir)
	report.RecEncoder = strings.TrimSpace(recEncoder)

	isAdvanced := strings.EqualFold(report.CurrentMode, "Advanced")
	isFFmpeg := strings.EqualFold(report.RecType, "FFmpeg")
	isMKV := strings.EqualFold(report.RecFormat, "mkv")

	if !isAdvanced {
		report.Warnings = append(report.Warnings, fmt.Sprintf("Output Mode is %s (must be Advanced)", displayParamValue(report.CurrentMode)))
		report.Changes = append(report.Changes, ProfileChange{
			Category: "Output",
			Name:     "Mode",
			Label:    "Output Mode",
			Current:  displayParamValue(report.CurrentMode),
			Desired:  "Advanced",
		})
	}
	if isFFmpeg {
		report.Warnings = append(report.Warnings, "Recording Type is Custom Output (FFmpeg) (must be Standard)")
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecType",
			Label:    "Recording Type",
			Current:  displayParamValue(report.RecType),
			Desired:  "Standard",
		})
	}
	if !isMKV {
		report.Warnings = append(report.Warnings, fmt.Sprintf("Recording Format is %s (must be mkv; Hybrid MP4 breaks splitting)", displayParamValue(report.RecFormat)))
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecFormat2",
			Label:    "Recording Format",
			Current:  displayParamValue(report.RecFormat),
			Desired:  "mkv",
		})
	}
	if !report.SplitEnabled {
		report.Warnings = append(report.Warnings, "Automatic File Splitting is disabled")
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecSplitFile",
			Label:    "Automatic File Splitting",
			Current:  "false",
			Desired:  "true",
		})
	}

	report.SplitConfigOK = isAdvanced && !isFFmpeg && report.SplitEnabled

	if !strings.EqualFold(report.SplitType, "Time") {
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecSplitFileType",
			Label:    "Split Mode",
			Current:  displayParamValue(report.SplitType),
			Desired:  "Time",
		})
	}
	desiredMinutesStr := strconv.Itoa(targetChunkMinutes)
	if report.SplitTimeMin != targetChunkMinutes {
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecSplitFileTime",
			Label:    "Split Interval (minutes)",
			Current:  displayParamValue(strings.TrimSpace(splitTimeRaw)),
			Desired:  desiredMinutesStr,
		})
	}

	if targetRecordDir != "" && report.RecordDir != targetRecordDir {
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecFilePath",
			Label:    "Recording Path",
			Current:  displayParamValue(report.RecordDir),
			Desired:  targetRecordDir,
		})
	} else if !isAdvanced && report.RecordDir == "" && report.SimpleRecordDir != "" {
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecFilePath",
			Label:    "Recording Path (preserved from Simple mode)",
			Current:  "(unset)",
			Desired:  report.SimpleRecordDir,
		})
	}

	if !isAdvanced && report.RecEncoder == "" {
		report.Changes = append(report.Changes, ProfileChange{
			Category: "AdvOut",
			Name:     "RecEncoder",
			Label:    "Recording Encoder (Use stream encoder)",
			Current:  "(unset)",
			Desired:  "none",
		})
	}

	return report, nil
}

// ConfigureDVRProfile applies all recommended DVR settings to the active OBS profile.
// If recording is active, it stops recording before applying changes and restarts afterward.
func (c *Client) ConfigureDVRProfile(ctx context.Context, opts ConfigureDVROptions) (ConfigureDVRResult, error) {
	report, err := c.InspectDVRProfile(ctx, opts.ChunkMinutes, opts.RecordDir)
	if err != nil {
		return ConfigureDVRResult{}, err
	}

	res := ConfigureDVRResult{
		ProfileName: report.ProfileName,
	}
	if len(report.Changes) == 0 {
		return res, nil
	}

	active, _, statusErr := c.GetRecordStatus(ctx)
	if statusErr == nil && active {
		res.WasRecording = true
		if _, err := c.StopRecord(ctx); err != nil {
			return res, fmt.Errorf("stop recording before applying OBS settings: %w", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			stillActive, _, err := c.GetRecordStatus(ctx)
			if err != nil || !stillActive {
				break
			}
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	for _, ch := range report.Changes {
		if err := c.SetProfileParameter(ctx, ch.Category, ch.Name, ch.Desired); err != nil {
			return res, fmt.Errorf("set %s/%s=%q: %w", ch.Category, ch.Name, ch.Desired, err)
		}
		res.Applied = append(res.Applied, ch)
	}

	if dir := strings.TrimSpace(opts.RecordDir); dir != "" {
		if err := c.SetRecordDirectory(ctx, dir); err != nil {
			c.logger.Warn("SetRecordDirectory fallback failed after profile update", "dir", dir, "err", err)
		}
	}

	res.RequiresOBSRestart = !strings.EqualFold(report.CurrentMode, "Advanced")

	if res.WasRecording || (!res.RequiresOBSRestart && opts.RestartRecording) {
		if err := c.StartRecord(ctx); err != nil {
			return res, fmt.Errorf("restart recording after applying OBS settings: %w", err)
		}
		res.RestartedRecording = true
	}

	return res, nil
}
