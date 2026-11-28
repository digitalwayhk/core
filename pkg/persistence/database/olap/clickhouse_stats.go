// 本文件实现 ClickHouse 多粒度时间物化视图创建与聚合查询。
package olap

import (
	"fmt"
	"time"
)

// 查询分钟统计数据
func (ch *ClickHouse) QueryMinuteStats(tableName string, startTime, endTime time.Time) ([]map[string]interface{}, error) {
	viewName := fmt.Sprintf("%s_stats_minute", tableName)

	var results []map[string]interface{}
	err := ch.db.Table(viewName).
		Where("stat_time BETWEEN ? AND ?", startTime, endTime).
		Order("stat_time DESC").
		Find(&results).Error

	return results, err
}

// 查询统计数据
func (ch *ClickHouse) QueryHourlyStats(tableName string, startTime, endTime time.Time) ([]map[string]interface{}, error) {
	viewName := fmt.Sprintf("%s_stats_hourly", tableName)

	var results []map[string]interface{}
	err := ch.db.Table(viewName).
		Where("stat_time BETWEEN ? AND ?", startTime, endTime).
		Order("stat_time DESC").
		Find(&results).Error

	return results, err
}

func (ch *ClickHouse) QueryDailyStats(tableName string, startDate, endDate time.Time) ([]map[string]interface{}, error) {
	viewName := fmt.Sprintf("%s_stats_daily", tableName)

	var results []map[string]interface{}
	err := ch.db.Table(viewName).
		Where("stat_date BETWEEN ? AND ?", startDate, endDate).
		Order("stat_date DESC").
		Find(&results).Error

	return results, err
}

// 通用查询方法 - 支持所有粒度
func (ch *ClickHouse) QueryStats(tableName string, granularity string, startTime, endTime time.Time) ([]map[string]interface{}, error) {
	var viewName string
	var timeField string

	switch granularity {
	case "minute":
		viewName = fmt.Sprintf("%s_stats_minute", tableName)
		timeField = "stat_time"
	case "hour", "hourly":
		viewName = fmt.Sprintf("%s_stats_hourly", tableName)
		timeField = "stat_time"
	case "day", "daily":
		viewName = fmt.Sprintf("%s_stats_daily", tableName)
		timeField = "stat_date"
	case "month", "monthly":
		viewName = fmt.Sprintf("%s_stats_monthly", tableName)
		timeField = "stat_month"
	default:
		return nil, fmt.Errorf("不支持的时间粒度: %s", granularity)
	}

	var results []map[string]interface{}
	err := ch.db.Table(viewName).
		Where(fmt.Sprintf("%s BETWEEN ? AND ?", timeField), startTime, endTime).
		Order(fmt.Sprintf("%s DESC", timeField)).
		Find(&results).Error

	return results, err
}

// 查询月度统计时，自动添加数据状态
func (ch *ClickHouse) QueryMonthlyStats(tableName string, startTime, endTime time.Time) ([]map[string]interface{}, error) {
	viewName := fmt.Sprintf("%s_stats_monthly", tableName)

	var results []map[string]interface{}
	err := ch.db.Table(viewName).
		Where("stat_month BETWEEN ? AND ?", startTime, endTime).
		Order("stat_month DESC").
		Find(&results).Error

	if err != nil {
		return nil, err
	}

	//  添加数据状态标识
	now := time.Now()
	sourceTTLDays := 365 // 源表 TTL

	for _, result := range results {
		if statMonth, ok := result["stat_month"].(time.Time); ok {
			daysOld := int(now.Sub(statMonth).Hours() / 24)

			//  判断源数据是否还存在
			if daysOld > sourceTTLDays {
				result["data_status"] = "archived" // 已归档（源数据已删除）
				result["has_detail"] = false       // 无法查看明细
			} else {
				result["data_status"] = "active" // 活跃（源数据存在）
				result["has_detail"] = true      // 可以查看明细
			}

			result["days_old"] = daysOld
		}
	}

	return results, nil
}
