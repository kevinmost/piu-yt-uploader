//go:build !windows

package gamedetect

import (
	"context"
	"image"
)

type unavailableOCREngine struct{}

// NewSystemOCR returns a stub engine on non-Windows platforms.
func NewSystemOCR() OCREngine {
	return unavailableOCREngine{}
}

func (unavailableOCREngine) RecognizeBatch(context.Context, map[string]image.Image) (map[string]string, error) {
	return nil, ErrOCRUnavailable
}
