//go:build windows

package gamedetect

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

type windowsOCREngine struct{}

// NewSystemOCR returns an offline OCR engine backed by Windows 10/11 Windows.Media.Ocr.
func NewSystemOCR() OCREngine {
	return windowsOCREngine{}
}

const windowsOCRScript = `
$ErrorActionPreference = 'Stop'
$dir = $args[0]
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Storage.StorageFile,Windows.Storage,ContentType=WindowsRuntime]
$null = [Windows.Storage.Streams.IRandomAccessStream,Windows.Storage.Streams,ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.BitmapDecoder,Windows.Graphics.Imaging,ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.SoftwareBitmap,Windows.Graphics.Imaging,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrEngine,Windows.Media.Ocr,ContentType=WindowsRuntime]
$null = [Windows.Media.Ocr.OcrResult,Windows.Media.Ocr,ContentType=WindowsRuntime]

$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
  $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`" + `1'
})[0]

Function Await($WinRtTask, $ResultType) {
  $asTask = $asTaskGeneric.MakeGenericMethod($ResultType)
  $netTask = $asTask.Invoke($null, @($WinRtTask))
  $netTask.Wait(-1) | Out-Null
  return $netTask.Result
}

$engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()
if ($null -eq $engine) {
  Write-Output '{}'
  exit 0
}

$results = @{}
Get-ChildItem -Path $dir -Filter '*.png' | ForEach-Object {
  $key = [System.IO.Path]::GetFileNameWithoutExtension($_.Name)
  $file = Await ([Windows.Storage.StorageFile]::GetFileFromPathAsync($_.FullName)) ([Windows.Storage.StorageFile])
  $stream = Await ($file.OpenAsync([Windows.Storage.FileAccessMode]::Read)) ([Windows.Storage.Streams.IRandomAccessStream])
  try {
    $decoder = Await ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($stream)) ([Windows.Graphics.Imaging.BitmapDecoder])
    $bitmap = Await ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
    $ocrRes = Await ($engine.RecognizeAsync($bitmap)) ([Windows.Media.Ocr.OcrResult])
    $results[$key] = $ocrRes.Text
  } finally {
    $stream.Dispose()
  }
}
$results | ConvertTo-Json -Compress
`

func (windowsOCREngine) RecognizeBatch(ctx context.Context, images map[string]image.Image) (map[string]string, error) {
	if len(images) == 0 {
		return map[string]string{}, nil
	}
	dir, err := os.MkdirTemp("", "stream-cab-ocr-*")
	if err != nil {
		return nil, fmt.Errorf("create ocr temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	for key, img := range images {
		if img == nil {
			continue
		}
		p := filepath.Join(dir, key+".png")
		f, err := os.Create(p)
		if err != nil {
			return nil, fmt.Errorf("create ocr crop %s: %w", key, err)
		}
		encErr := png.Encode(f, img)
		closeErr := f.Close()
		if encErr != nil {
			return nil, fmt.Errorf("encode ocr crop %s: %w", key, encErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close ocr crop %s: %w", key, closeErr)
		}
	}

	scriptPath := filepath.Join(dir, "ocr.ps1")
	if err := os.WriteFile(scriptPath, []byte(windowsOCRScript), 0o600); err != nil {
		return nil, fmt.Errorf("write ocr script: %w", err)
	}

	cmd := exec.CommandContext(ctx, "powershell.exe",
		"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden",
		"-File", scriptPath, dir,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("windows ocr: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("decode windows ocr output %q: %w", raw, err)
	}
	return out, nil
}
