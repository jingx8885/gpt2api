package service

import (
	"testing"

	"github.com/kleinai/backend/internal/provider"
)

func TestDefaultPriceFnChargesGPTImage2(t *testing.T) {
	got := DefaultPriceFn("gpt-image-2", provider.KindImage, nil)
	if got != 400 {
		t.Fatalf("DefaultPriceFn(gpt-image-2) = %d, want 400", got)
	}
}
