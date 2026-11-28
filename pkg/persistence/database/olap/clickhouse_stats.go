// 本文件实现 ClickHouse 多粒度时间物化视图创建与聚合查询。
package olap

import (
	"fmt"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
)

// 创建时间维度统计视图
func (ch *ClickHouse) createTimeBasedViews(model interface{}, tableName string) error {
	// 获取数值型字段（用于聚合）
	numericFields := ch.getNumericFields(model)
	decimalFields := ch.getDecimalFields(model)

	//  1. 创建分钟统计视图
	if err := ch.createMinuteView(tableName, numericFields, decimalFields); err != nil {
		return err
	}

	// 2. 创建小时统计视图
	if err := ch.createHourlyView(tableName, numericFields, decimalFields); err != nil {
		return err
	}

	// 3. 创建日统计视图
	if err := ch.createDailyView(tableName, numericFields, decimalFields); err != nil {
		return err
	}

	// 4. 创建月统计视图
	if err := ch.createMonthlyView(tableName, numericFields, decimalFields); err != nil {
		return err
	}

	return nil
}

func (ch *ClickHouse) getAggregations(numericFields, decimalFields []string) []string {
	var aggregations []string
	aggregations = append(aggregations, "count() as record_count")

	// 普通数值字段
	for _, field := range numericFields {
		aggregations = append(aggregations,
			fmt.Sprintf("sum(%s) as total_%s", field, field),
			fmt.Sprintf("avg(%s) as avg_%s", field, field),
			fmt.Sprintf("max(%s) as max_%s", field, field),
			fmt.Sprintf("min(%s) as min_%s", field, field),
		)
	}

	//  Decimal 字段 - 使用 toString() 保持精度
	for _, field := range decimalFields {
		aggregations = append(aggregations,
			fmt.Sprintf("sum(%s) as total_%s", field, field),
			//  修复: avg() 需要显式转换回 Decimal
			fmt.Sprintf("CAST(avg(%s) AS Decimal(20, 8)) as avg_%s", field, field),
			fmt.Sprintf("max(%s) as max_%s", field, field),
			fmt.Sprintf("min(%s) as min_%s", field, field),
		)
	}
	return aggregations
}

// 创建分钟统计视图 (支持 Decimal)
func (ch *ClickHouse) createMinuteView(tableName string, numericFields, decimalFields []string) error {
	viewName := fmt.Sprintf("%s_stats_minute", tableName)

	aggregations := ch.getAggregations(numericFields, decimalFields)

	sql := fmt.Sprintf(`
        CREATE MATERIALIZED VIEW IF NOT EXISTS %s
        ENGINE = SummingMergeTree()
        PARTITION BY toYYYYMMDD(stat_time)
        ORDER BY stat_time
        TTL stat_time + INTERVAL 7 DAY
        POPULATE
        AS SELECT
            toStartOfMinute(created_at) as stat_time,
            %s
        FROM %s
        GROUP BY stat_time
    `, viewName, strings.Join(aggregations, ",\n\t\t\t"), tableName)

	if err := ch.db.Exec(sql).Error; err != nil {
		return fmt.Errorf("创建分钟视图失败: %w", err)
	}

	logx.Infof(" 创建分钟统计视图成功 [%s]", viewName)
	return nil
}

// 创建小时统计视图 (支持 Decimal)
func (ch *ClickHouse) createHourlyView(tableName string, numericFields, decimalFields []string) error {
	viewName := fmt.Sprintf("%s_stats_hourly", tableName)

	aggregations := ch.getAggregations(numericFields, decimalFields)

	sql := fmt.Sprintf(`
        CREATE MATERIALIZED VIEW IF NOT EXISTS %s
        ENGINE = SummingMergeTree()
        PARTITION BY toYYYYMM(stat_time)
        ORDER BY stat_time
        POPULATE
        AS SELECT
            toStartOfHour(created_at) as stat_time,
            %s
        FROM %s
        GROUP BY stat_time
    `, viewName, strings.Join(aggregations, ",\n\t\t\t"), tableName)

	if err := ch.db.Exec(sql).Error; err != nil {
		return fmt.Errorf("创建小时视图失败: %w", err)
	}

	logx.Infof(" 创建小时统计视图成功 [%s]", viewName)
	return nil
}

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

// 创建日统计视图 (支持 Decimal)
func (ch *ClickHouse) createDailyView(tableName string, numericFields, decimalFields []string) error {
	viewName := fmt.Sprintf("%s_stats_daily", tableName)

	aggregations := ch.getAggregations(numericFields, decimalFields)

	sql := fmt.Sprintf(`
        CREATE MATERIALIZED VIEW IF NOT EXISTS %s
        ENGINE = SummingMergeTree()
        PARTITION BY toYYYYMM(stat_date)
        ORDER BY stat_date
        POPULATE
        AS SELECT
            toDate(created_at) as stat_date,
            %s
        FROM %s
        GROUP BY stat_date
    `, viewName, strings.Join(aggregations, ",\n\t\t\t"), tableName)

	if err := ch.db.Exec(sql).Error; err != nil {
		return fmt.Errorf("创建日视图失败: %w", err)
	}

	logx.Infof(" 创建日统计视图成功 [%s]", viewName)
	return nil
}

// 创建月统计视图 (支持 Decimal)
func (ch *ClickHouse) createMonthlyView(tableName string, numericFields, decimalFields []string) error {
	viewName := fmt.Sprintf("%s_stats_monthly", tableName)

	aggregations := ch.getAggregations(numericFields, decimalFields)

	sql := fmt.Sprintf(`
        CREATE MATERIALIZED VIEW IF NOT EXISTS %s
        ENGINE = SummingMergeTree()
        PARTITION BY toYear(stat_month)
        ORDER BY stat_month
        POPULATE
        AS SELECT
            toStartOfMonth(created_at) as stat_month,
            %s
        FROM %s
        GROUP BY stat_month
    `, viewName, strings.Join(aggregations, ",\n\t\t\t"), tableName)

	if err := ch.db.Exec(sql).Error; err != nil {
		return fmt.Errorf("创建月视图失败: %w", err)
	}

	logx.Infof(" 创建月统计视图成功 [%s]", viewName)
	return nil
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
