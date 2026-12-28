package backup

import (
	"os"
	"testing"
)

// 期望字节由本机 Python 3.13.17 生成：
// json.dumps(status, indent=2)（ensure_ascii=True、无末尾换行）。
func TestRestoreStatusJSONMatchesPythonOracle(t *testing.T) {
	env := newBackupTestEnv(t)
	finished := "2026-03-04T05:10:00+00:00"
	errorMessage := "下载失败 <&> 😀"
	remoteName := "primary"
	filename := "x.tar.gz"
	bytesTotal := int64(42)
	bytesDownloaded := int64(10)
	remoteID := int64(3)
	st := &RestoreStatus{
		RunID: 7, Phase: "failed", StartedAt: "2026-03-04T05:09:07+00:00",
		FinishedAt: &finished, BytesTotal: &bytesTotal, BytesDownloaded: &bytesDownloaded,
		ErrorMessage: &errorMessage, ExtractedPath: nil,
		SourceRemoteID: &remoteID, SourceRemoteName: &remoteName, BackupFilename: &filename,
	}
	env.svc.writeRestoreStatus(7, st)
	raw, err := os.ReadFile(env.svc.statusPath(7))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"run_id\": 7,\n  \"phase\": \"failed\",\n  \"started_at\": \"2026-03-04T05:09:07+00:00\",\n  \"finished_at\": \"2026-03-04T05:10:00+00:00\",\n  \"bytes_total\": 42,\n  \"bytes_downloaded\": 10,\n  \"error_message\": \"\\u4e0b\\u8f7d\\u5931\\u8d25 <&> \\ud83d\\ude00\",\n  \"extracted_path\": null,\n  \"source_remote_id\": 3,\n  \"source_remote_name\": \"primary\",\n  \"backup_filename\": \"x.tar.gz\"\n}"
	if string(raw) != want {
		t.Fatalf("status.json bytes = %q want %q", raw, want)
	}
}
