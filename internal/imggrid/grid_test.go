package imggrid

import (
	"image"
	"image/color"
	"math"
	"testing"

	"github.com/guix4ever/niangao/internal/protocol"
)

func TestRulerGridAndPatchDiff(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 400, 300))
	for y := 0; y < 300; y++ {
		for x := 0; x < 400; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 220, G: 210, B: 200, A: 255})
		}
	}

	diff := NewPatchDiffAnalyzer()
	r1, d1 := diff.Analyze(img)
	if r1 != 1.0 || len(d1) == 0 {
		t.Fatalf("expected initial keyframe ratio 1.0, got %.3f", r1)
	}
	r2, _ := diff.Analyze(img)
	if r2 != 0.0 {
		t.Fatalf("expected identical frame ratio 0.0, got %.3f", r2)
	}

	// Mutate a region and verify patch diff detects it
	for y := 40; y < 140; y++ {
		for x := 50; x < 180; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 20, G: 30, B: 40, A: 255})
		}
	}
	r3, _ := diff.Analyze(img)
	if r3 <= 0.05 {
		t.Fatalf("expected region mutation detected by patch diff, got %.3f", r3)
	}

	cx, cy := 500.0, 500.0
	DrawCalibrationRulerGrid(img, &cx, &cy)
	jpegBytes, err := EncodeJPEG(img, 80)
	if err != nil || len(jpegBytes) < 512 {
		t.Fatalf("EncodeJPEG failed: err=%v len=%d", err, len(jpegBytes))
	}
}

func TestMultiCoordSpaceResolution(t *testing.T) {
	px, py := 683.0, 366.0
	actPixel := protocol.GUIActionSpec{
		Kind:       "click",
		X:          &px,
		Y:          &py,
		CoordSpace: "pixel",
	}
	res := actPixel.ResolveLogicalCoordsWithFrame(1440, 900, 1366, 732)
	if res.CoordSpace != "logical" || res.X == nil || res.Y == nil {
		t.Fatalf("expected logical coords, got %+v", res)
	}
	if math.Abs(*res.X-720.0) > 1.0 || math.Abs(*res.Y-450.0) > 1.0 {
		t.Fatalf("expected (720,450), got (%.1f, %.1f)", *res.X, *res.Y)
	}
}
