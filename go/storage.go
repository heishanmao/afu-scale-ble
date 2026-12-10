package main

// 存储策略：
//   - 最近 detailKeepDays 天：每天一个 measurements-YYYY-MM-DD.jsonl 明细文件
//   - 更早的数据：按「日期 + 成员」压缩成 summary.jsonl 里的一条汇总，长期保留
//   - 旧的单文件 measurements.jsonl 首次启动自动迁移，并保留 .migrated-* 备份

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	detailKeepDays = 1
	detailPrefix   = "measurements-"
	detailSuffix   = ".jsonl"
	summaryName    = "summary.jsonl"
	legacyName     = "measurements.jsonl"
)

var dataMu sync.Mutex

func detailPath(date string) string {
	return filepath.Join(dataDir, detailPrefix+date+detailSuffix)
}

func recordTime(rec map[string]interface{}) string {
	t, _ := rec["time"].(string)
	return t
}

func recordDate(rec map[string]interface{}) string {
	t := recordTime(rec)
	if len(t) >= 10 {
		return t[:10]
	}
	return nowLocal().Format("2006-01-02")
}

func recordMember(rec map[string]interface{}) string {
	s, _ := rec["member_id"].(string)
	return s
}

func recordKey(rec map[string]interface{}) string {
	return recordTime(rec) + "|" + recordMember(rec) + "|" + fmt.Sprint(rec["weight_kg"])
}

func avgFloats(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	total := 0.0
	for _, v := range vals {
		total += v
	}
	return total / float64(len(vals))
}

func readJSONL(path string) []map[string]interface{} {
	rows := []map[string]interface{}{}
	f, err := os.Open(path)
	if err != nil {
		return rows
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err == nil {
			rows = append(rows, rec)
		}
	}
	return rows
}

// readAllRecords 返回「历史汇总 + 最近明细」，按时间正序。
func readAllRecords() []map[string]interface{} {
	dataMu.Lock()
	defer dataMu.Unlock()
	rows := readJSONL(filepath.Join(dataDir, summaryName))
	entries, err := os.ReadDir(dataDir)
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, detailPrefix) || !strings.HasSuffix(name, detailSuffix) {
				continue
			}
			rows = append(rows, readJSONL(filepath.Join(dataDir, name))...)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return recordTime(rows[i]) < recordTime(rows[j])
	})
	return rows
}

func appendUniqueJSONL(path string, rec map[string]interface{}) bool {
	key := recordKey(rec)
	for _, old := range readJSONL(path) {
		if recordKey(old) == key {
			return false
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return false
	}
	defer f.Close()
	b, _ := json.Marshal(rec)
	_, _ = f.Write(append(b, '\n'))
	return true
}

func buildDailySummary(date, memberID, memberName string, recs []map[string]interface{}) map[string]interface{} {
	sort.SliceStable(recs, func(i, j int) bool { return recordTime(recs[i]) < recordTime(recs[j]) })
	// 代表值取当天最早一次有效测量（更接近晨起空腹，跨天可比）；
	// 体成分取当天第一条有阻抗的记录，保证体重和体脂来自同一测量条件。
	var repRec, bodyRec, latestRec map[string]interface{}
	weights, bfVals, muscleVals := []float64{}, []float64{}, []float64{}
	for _, r := range recs {
		if w, ok := toFloat(r["weight_kg"]); ok && w > 2 {
			if repRec == nil {
				repRec = r
			}
			weights = append(weights, w)
		}
		if be, ok := r["body_estimation"].(map[string]interface{}); ok {
			if bodyRec == nil {
				bodyRec = r
			}
			if v, ok := toFloat(be["body_fat_percent"]); ok {
				bfVals = append(bfVals, v)
			}
			if v, ok := toFloat(be["muscle_percent"]); ok {
				muscleVals = append(muscleVals, v)
			}
		}
		latestRec = r
	}
	if bodyRec == nil {
		bodyRec = repRec
	}
	if latestRec == nil && len(recs) > 0 {
		latestRec = recs[len(recs)-1]
	}
	sum := map[string]interface{}{
		"time":       date + "T08:00:00", // 只用于按天排序/展示，代表早晨那次
		"date":       date,
		"source":     "daily-summary",
		"aggregated": true,
		"samples":    len(recs),
		"member_id":  memberID,
	}
	if memberName != "" {
		sum["member_name"] = memberName
	}
	if repRec != nil {
		if w, ok := toFloat(repRec["weight_kg"]); ok {
			sum["weight_kg"] = w
		}
		if v, ok := repRec["bmi"]; ok {
			sum["bmi"] = v
		}
	}
	if len(weights) > 0 {
		total, minW, maxW := 0.0, weights[0], weights[0]
		for _, w := range weights {
			total += w
			if w < minW {
				minW = w
			}
			if w > maxW {
				maxW = w
			}
		}
		sum["weight_avg"] = roundTo(total/float64(len(weights)), 2)
		sum["weight_min"] = minW
		sum["weight_max"] = maxW
	}
	if len(bfVals) > 0 {
		sum["body_fat_avg"] = roundTo(avgFloats(bfVals), 1)
	}
	if len(muscleVals) > 0 {
		sum["muscle_avg"] = roundTo(avgFloats(muscleVals), 1)
	}
	if bodyRec != nil {
		if v, ok := bodyRec["body_estimation"]; ok {
			sum["body_estimation"] = v
		}
		if v, ok := bodyRec["impedance"]; ok {
			sum["impedance"] = v
		}
	}
	if latestRec != nil {
		if v, ok := latestRec["battery"]; ok {
			sum["battery"] = v
		}
	}
	return sum
}

func writeSummaryLocked(sum map[string]map[string]interface{}) {
	keys := make([]string, 0, len(sum))
	for k := range sum {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tmp := filepath.Join(dataDir, summaryName+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	for _, k := range keys {
		b, _ := json.Marshal(sum[k])
		_, _ = f.Write(append(b, '\n'))
	}
	_ = f.Close()
	_ = os.Rename(tmp, filepath.Join(dataDir, summaryName))
}

// rollupOldDetailsLocked 把超过保留窗口的明细压成每日汇总并删除明细文件。
func rollupOldDetailsLocked() {
	cutoff := nowLocal().AddDate(0, 0, -(detailKeepDays - 1)).Format("2006-01-02")
	summaryPath := filepath.Join(dataDir, summaryName)
	sum := map[string]map[string]interface{}{}
	for _, rec := range readJSONL(summaryPath) {
		date, _ := rec["date"].(string)
		if date == "" {
			date = recordDate(rec)
		}
		sum[date+"|"+recordMember(rec)] = rec
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	changed := false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, detailPrefix) || !strings.HasSuffix(name, detailSuffix) {
			continue
		}
		date := strings.TrimSuffix(strings.TrimPrefix(name, detailPrefix), detailSuffix)
		if date >= cutoff {
			continue
		}
		path := filepath.Join(dataDir, name)
		grouped := map[string][]map[string]interface{}{}
		names := map[string]string{}
		for _, rec := range readJSONL(path) {
			mid := recordMember(rec)
			grouped[mid] = append(grouped[mid], rec)
			if n, ok := rec["member_name"].(string); ok && n != "" {
				names[mid] = n
			}
		}
		for mid, recs := range grouped {
			key := date + "|" + mid
			if _, ok := sum[key]; ok {
				continue // 已汇总过，重启不重复
			}
			sum[key] = buildDailySummary(date, mid, names[mid], recs)
			changed = true
		}
		_ = os.Remove(path)
	}
	if changed {
		writeSummaryLocked(sum)
		logf("已将 %s 之前的明细压缩为每日汇总（保留最近 %d 天）", cutoff, detailKeepDays)
	}
}

// migrateLegacyLocked 首次启动时把旧的单文件拆到每日文件，保留原始备份。
func migrateLegacyLocked() {
	legacy := filepath.Join(dataDir, legacyName)
	if _, err := os.Stat(legacy); os.IsNotExist(err) {
		return
	}
	recs := readJSONL(legacy)
	for _, rec := range recs {
		appendUniqueJSONL(detailPath(recordDate(rec)), rec)
	}
	rollupOldDetailsLocked()
	bak := legacy + ".migrated-" + nowLocal().Format("20060102-150405")
	if err := os.Rename(legacy, bak); err == nil {
		logf("旧数据已按天拆分，原文件备份为 %s", filepath.Base(bak))
	}
}

// prepareStorage 启动时调用：迁移旧文件并按保留窗口生成汇总。
func prepareStorage() {
	dataMu.Lock()
	defer dataMu.Unlock()
	migrateLegacyLocked()
	rollupOldDetailsLocked()
}

func saveRecord(rec map[string]interface{}) {
	dataMu.Lock()
	defer dataMu.Unlock()
	if appendUniqueJSONL(detailPath(recordDate(rec)), rec) {
		logf("已写入记录: %vkg / %v", rec["weight_kg"], rec["member_name"])
	} else {
		logf("重复记录，跳过: %vkg / %v", rec["weight_kg"], rec["member_name"])
	}
	rollupOldDetailsLocked()
}
