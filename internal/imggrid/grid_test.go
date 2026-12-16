package imggrid

import (
	"image"
	"image/color"
	"math"
	"testing"

	"github.com/guix4ever/niangao/internal/protocol"
)

func TestPrivacyMaskAndRulerGridAndPatchDiff(t *testing.T) {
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

	// Apply privacy mask isolating a single window rect (logical 100..200, 50..150 on a 400x300 screen)
	ApplyPrivacyMask(img, 400, 300, []protocol.LogicalRect{
		{X: 100, Y: 50, W: 100, H: 100},
	})

	outside := img.RGBAAt(10, 10)
	if outside.R != 11 || outside.G != 13 || outside.B != 18 {
		t.Fatalf("expected outside pixel redacted to #0B0D12, got %+v", outside)
	}
	inside := img.RGBAAt(150, 100)
	if inside.R != 220 || inside.G != 210 || inside.B != 200 {
		t.Fatalf("expected inside target window pixel preserved, got %+v", inside)
	}

	r3, _ := diff.Analyze(img)
	if r3 <= 0.5 {
		t.Fatalf("expected privacy mask change detected by patch diff, got %.3f", r3)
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
	// Screen is 1440x900 logical points, captured screenshot is 1366x732 px -> center (683,366) must map to (720,450)!
	res := actPixel.ResolveLogicalCoordsWithFrame(1440, 900, 1366, 732)
	if res.CoordSpace != "logical" || res.X == nil || res.Y == nil {
		t.Fatalf("expected logical coords, got %+v", res)
	}
	if math.Abs(*res.X-720.0) > 1.0 || math.Abs(*res.Y-450.0) > 1.0 {
		t.Fatalf("expected (720,450), got (%.1f, %.1f)", *res.X, *res.Y)
	}
}
