package read

import (
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
)

func TestDecodeGalleryRefsKeepsOriginalArrayIndex(t *testing.T) {
	raw := `["invalid",42,{"fileName":"x.jpg"},{"fileName":null},{"fileName":"y.jpg","cloudFileId":"cloud-1","originalName":"Y %_ receipt"}]`
	row := galleryTxRow{syncID: "tx-1", attachmentsRaw: &raw}
	refs := decodeGalleryRefs(row)
	if len(refs) != 2 {
		t.Fatalf("refs = %+v", refs)
	}
	if refs[0].key != "local:tx-1:2" || refs[0].cloudID != "" || refs[0].attachment["fileName"] != "x.jpg" {
		t.Fatalf("pending ref = %+v", refs[0])
	}
	if refs[1].key != "cloud-1" || refs[1].cloudID != "cloud-1" ||
		refs[1].attachment["originalName"] != "Y %_ receipt" {
		t.Fatalf("cloud ref = %+v", refs[1])
	}
	empty := ""
	if got := decodeGalleryRefs(galleryTxRow{syncID: "tx-2", attachmentsRaw: &empty}); len(got) != 0 {
		t.Fatalf("empty refs = %+v", got)
	}
	broken := "broken JSON"
	if got := decodeGalleryRefs(galleryTxRow{syncID: "tx-3", attachmentsRaw: &broken}); len(got) != 0 {
		t.Fatalf("broken refs = %+v", got)
	}
	if got := decodeGalleryRefs(galleryTxRow{syncID: "tx-4"}); len(got) != 0 {
		t.Fatalf("nil refs = %+v", got)
	}
}

func TestGalleryLiteralContainsAndTimeFormat(t *testing.T) {
	if !galleryContainsFoldASCII("Food Receipt 100%_raw.jpg", "food receipt") {
		t.Fatal("ASCII case-insensitive search failed")
	}
	if !galleryContainsFoldASCII("Food Receipt 100%_raw.jpg", "100%_") {
		t.Fatal("literal percent/underscore should match")
	}
	if galleryContainsFoldASCII("Food Receipt 100Xraw.jpg", "100%_") {
		t.Fatal("percent/underscore must not act as wildcard")
	}
	if galleryContainsFoldASCII("Äpfel", "äpfel") {
		t.Fatal("non-ASCII case folding differs from SQLite LIKE")
	}
	if galleryAmountText(12.0) != "12.0" || galleryAmountText(12.5) != "12.5" {
		t.Fatalf("amount text = %q %q", galleryAmountText(12.0), galleryAmountText(12.5))
	}
	if httpx.FormatTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) != "2026-01-01T00:00:00+00:00" {
		t.Fatal("time format")
	}
}
