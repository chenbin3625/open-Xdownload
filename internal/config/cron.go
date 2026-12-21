package config

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

var cronLocationCache sync.Map // map[string]*time.Location

func loadCronLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" || tz == "UTC" {
		return time.UTC, nil
	}
	if cached, ok := cronLocationCache.Load(tz); ok {
		return cached.(*time.Location), nil
	}
	loaded, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("无效的时区: %s", tz)
	}
	cronLocationCache.Store(tz, loaded)
	return loaded, nil
}

var maxDaysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

func (s *CronSchedule) isSatisfiable() bool {
	if !s.domWild && !s.dowWild {
		return true
	}
	for m := 1; m <= 12; m++ {
		if !s.months[m] {
			continue
		}
		for d := 1; d <= maxDaysInMonth[m]; d++ {
			if s.days[d] {
				return true
			}
		}
	}
	return false
}

// CronSchedule 表示一个标准 5 字段 Cron 表达式（分 时 日 月 周）。
// 支持 *、*/n、a-b、a-b/n、逗号列表以及 @hourly/@daily/@weekly/@monthly 宏。
type CronSchedule struct {
	minutes  [60]bool
	hours    [24]bool
	days     [32]bool // 1..31
	months   [13]bool // 1..12
	weekdays [7]bool  // 0..6 (0=Sunday, 7 normalized to 0)
	domWild  bool
	dowWild  bool
}

var cronMacros = map[string]string{
	"@hourly":  "0 * * * *",
	"@daily":   "0 0 * * *",
	"@weekly":  "0 0 * * 0",
	"@monthly": "0 0 1 * *",
}

// ParseCron 解析并校验 5 字段 Cron 表达式。
func ParseCron(expr string) (*CronSchedule, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("Cron 表达式不能为空")
	}
	if expanded, ok := cronMacros[strings.ToLower(trimmed)]; ok {
		trimmed = expanded
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, fmt.Errorf("Cron 表达式必须包含 5 个字段（分 时 日 月 周），当前为 %d 个", len(fields))
	}
	s := &CronSchedule{
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}
	if err := parseCronField(fields[0], 0, 59, false, s.minutes[:]); err != nil {
		return nil, fmt.Errorf("分钟字段无效: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, false, s.hours[:]); err != nil {
		return nil, fmt.Errorf("小时字段无效: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, false, s.days[:]); err != nil {
		return nil, fmt.Errorf("日期字段无效: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, false, s.months[:]); err != nil {
		return nil, fmt.Errorf("月份字段无效: %w", err)
	}
	if err := parseCronField(fields[4], 0, 7, true, s.weekdays[:]); err != nil {
		return nil, fmt.Errorf("星期字段无效: %w", err)
	}
	return s, nil
}

// ValidateCron 校验 Cron 表达式和可选时区。
func ValidateCron(expr, tz string) error {
	sched, err := ParseCron(expr)
	if err != nil {
		return err
	}
	if !sched.isSatisfiable() {
		return fmt.Errorf("Cron 表达式永远无法匹配有效日期: %s", strings.TrimSpace(expr))
	}
	if _, err := loadCronLocation(tz); err != nil {
		return err
	}
	return nil
}

// NextCronRun 返回 from 之后（严格晚于 from）的下一个触发时间（UTC）。
func NextCronRun(expr, tz string, from time.Time) (time.Time, error) {
	sched, err := ParseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	if !sched.isSatisfiable() {
		return time.Time{}, fmt.Errorf("Cron 表达式永远无法匹配有效日期: %s", strings.TrimSpace(expr))
	}
	loc, err := loadCronLocation(tz)
	if err != nil {
		return time.Time{}, err
	}
	next, ok := sched.Next(from.In(loc))
	if !ok {
		return time.Time{}, fmt.Errorf("Cron 表达式在未来 5 年内没有可触发的时间")
	}
	return next.UTC(), nil
}

// Next 返回严格晚于 from 的下一次触发时刻（保持 from 的时区）。
func (s *CronSchedule) Next(from time.Time) (time.Time, bool) {
	t := from.Truncate(time.Minute).Add(time.Minute)
	loc := t.Location()
	limit := t.AddDate(5, 0, 0)
	for !t.After(limit) {
		if !s.months[int(t.Month())] {
			y, m, _ := t.Date()
			nextMonth := time.Date(y, m+1, 1, 0, 0, 0, 0, loc)
			if !nextMonth.After(t) {
				nextMonth = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			}
			t = nextMonth
			continue
		}
		if !s.matchesDay(t) {
			y, m, d := t.Date()
			nextDay := time.Date(y, m, d+1, 0, 0, 0, 0, loc)
			if !nextDay.After(t) {
				nextDay = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			}
			t = nextDay
			continue
		}
		if !s.hours[t.Hour()] {
			// 按实际时间前进，避免构造夏令时跳过的本地时刻后退回当前小时。
			t = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			continue
		}
		if !s.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

func (s *CronSchedule) matchesDay(t time.Time) bool {
	domMatch := s.days[t.Day()]
	dowMatch := s.weekdays[int(t.Weekday())]
	// 标准 Vixie cron 语义：当日与周同时非通配时取并集，否则取交集。
	if !s.domWild && !s.dowWild {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func parseCronField(raw string, minVal, maxVal int, wrapSunday bool, target []bool) error {
	if raw == "" {
		return fmt.Errorf("不能为空")
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("包含空项")
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			pieces := strings.Split(part, "/")
			if len(pieces) != 2 || pieces[1] == "" {
				return fmt.Errorf("步长语法无效: %s", part)
			}
			parsedStep, err := strconv.Atoi(pieces[1])
			maxStep := maxVal - minVal + 1
			if err != nil || parsedStep <= 0 || parsedStep > maxStep {
				return fmt.Errorf("步长超出有效范围 [1-%d]: %s", maxStep, part)
			}
			step = parsedStep
			rangePart = pieces[0]
		}
		var start, end int
		switch {
		case rangePart == "*":
			start = minVal
			end = maxVal
			if wrapSunday && end == 7 {
				end = 6
			}
		case strings.Contains(rangePart, "-"):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 {
				return fmt.Errorf("区间语法无效: %s", part)
			}
			a, err := strconv.Atoi(bounds[0])
			if err != nil {
				return fmt.Errorf("起始值无效: %s", part)
			}
			b, err := strconv.Atoi(bounds[1])
			if err != nil {
				return fmt.Errorf("结束值无效: %s", part)
			}
			if a < minVal || b > maxVal || a > b {
				return fmt.Errorf("区间超出范围 [%d-%d]: %s", minVal, maxVal, part)
			}
			start, end = a, b
		default:
			v, err := strconv.Atoi(rangePart)
			if err != nil || v < minVal || v > maxVal {
				return fmt.Errorf("数值超出范围 [%d-%d]: %s", minVal, maxVal, part)
			}
			start = v
			if strings.Contains(part, "/") {
				end = maxVal
				if wrapSunday {
					if start == 7 {
						start = 0
					}
					if end == 7 {
						end = 6
					}
				}
			} else {
				end = v
			}
		}
		for v := start; v <= end; {
			idx := v
			if wrapSunday && idx == 7 {
				idx = 0
			}
			if idx >= 0 && idx < len(target) {
				target[idx] = true
			}
			if v > end-step {
				break
			}
			v += step
		}
	}
	anySet := false
	for _, set := range target {
		if set {
			anySet = true
			break
		}
	}
	if !anySet {
		return fmt.Errorf("未匹配任何有效值")
	}
	return nil
}
