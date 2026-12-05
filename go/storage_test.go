package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestDailyStorageRollup 验证：旧明细压缩为每日汇总，最近明细保留，旧文件被备份。
func TestDailyStorageRollup(t *testing.T) {
	dir := t.TempDir()
	old := dataDir
	dataDir = dir
	defer func() { dataDir = old }()

	oldDate := nowLocal().AddDate(0, 0, -5).Format("2006-01-02")
	today := nowLocal().Format("2006-01-02")

	mk := func(date, tm string, weight, bf float64) map[string]interface{} {
		return map[string]interface{}{
			"time":        date + "T" + tm,
			"member_id":   "u1",
			"member_name": "User",
			"weight_kg":   weight,
			"body_estimation": map[string]interface{}{
				"body_fat_percent": bf,
				"muscle_percent":   78.0,
			},
		}
	}
	recs := []map[string]interface{}{
		mk(oldDate, "08:00:00", 70.5, 18.0),
		mk(oldDate, "20:00:00", 71.1, 20.0),
		mk(today, "09:00:00", 70.8, 19.0),
	}
	legacy := filepath.Join(dir, legacyName)
	f, err := os.Create(legacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		b, _ := json.Marshal(rec)
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	_ = f.Close()

	prepareStorage()

	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("旧单文件应被重命名: %v", err)
	}
	if _, err := os.Stat(detailPath(oldDate)); !os.IsNotExist(err) {
		t.Fatalf("超过保留期的明细应删除: %v", err)
	}
	if _, err := os.Stat(detailPath(today)); err != nil {
		t.Fatalf("当天明细应保留: %v", err)
	}
	sum := readJSONL(filepath.Join(dir, summaryName))
	if len(sum) != 1 {
		t.Fatalf("应生成 1 条汇总，实际 %d", len(sum))
	}
	if sum[0]["date"] != oldDate || sum[0]["samples"] != float64(2) {
		t.Fatalf("汇总内容不对: %v", sum[0])
	}
	// 代表值取当天最早一次（70.5），均重另存为参考值（70.8）
	if w, ok := toFloat(sum[0]["weight_kg"]); !ok || w != 70.5 {
		t.Fatalf("汇总代表体重应为 70.5，实际 %v", sum[0]["weight_kg"])
	}
	if w, ok := toFloat(sum[0]["weight_avg"]); !ok || w != 70.8 {
		t.Fatalf("汇总日均体重应为 70.8，实际 %v", sum[0]["weight_avg"])
	}
	if v, ok := toFloat(sum[0]["body_fat_avg"]); !ok || v != 19.0 {
		t.Fatalf("汇总日均体脂应为 19.0，实际 %v", sum[0]["body_fat_avg"])
	}
	rows := readAllRecords()
	if len(rows) != 2 {
		t.Fatalf("API 应返回 1 汇总 + 1 明细，实际 %d", len(rows))
	}
	if rows[0]["source"] != "daily-summary" {
		t.Fatalf("第一条应为汇总: %v", rows[0])
	}
}
