package gateway

import "testing"

func TestGPTImageTokenCalculator(t *testing.T) {
	for _, tc := range []struct {
		size, quality string
		want          int
	}{
		{"1024x1024", "low", 196},
		{"1024x1024", "medium", 1756},
		{"1024x1024", "high", 7024},
		{"1024x1536", "low", 158},
		{"1536x1024", "medium", 1372},
		{"3840x2160", "low", 371},
		{"3840x2160", "medium", 3336},
		{"3840x2160", "high", 13342},
		{"3840X2160", "HIGH", 13342},
		{"512x512", "low", 145},
		{"1254x1254", "medium", 2058},
		{"1254x1254", "high", 8232},
		{"auto", "auto", 1756},
		{"1024", "", 1756},
		{"0x1024", "low", 196},
		{"1024x1024", "standard", 0},
	} {
		t.Run(tc.size+"_"+tc.quality, func(t *testing.T) {
			got := calculateGPTImageOutputTokensForImages("gpt-image-2.5-sunburst", tc.size, tc.quality, 1)
			if got != tc.want {
				t.Fatalf("output tokens = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGPTImageTokenCalculatorRejectsInvalidDimensionsOrQuality(t *testing.T) {
	calc := GPTImageTokenCalculator{}
	if _, err := calc.CalculateDimensions(0, 1024, "low"); err == nil {
		t.Fatal("accepted zero width")
	}
	if _, err := calc.CalculateDimensions(1024, 1024, "standard"); err == nil {
		t.Fatal("accepted unsupported quality")
	}
}

func TestGPTImageTokenCalculatorDefaultQualityUsesHigh(t *testing.T) {
	calc := GPTImageTokenCalculator{}
	if got := gptImageInputFallbackTokens(calc, "3840x2160"); got != 13342 {
		t.Fatalf("input fallback tokens = %d, want 13342", got)
	}
	if got, err := calc.CalculateDimensionsDefaultQuality(1024, 1024); err != nil || got != 7024 {
		t.Fatalf("input tokens = %d, %v, want 7024", got, err)
	}
}
