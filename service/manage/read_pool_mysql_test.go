package manage_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	"github.com/digitalwayhk/core/pkg/persistence/entity"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type readPoolLedger struct {
	*entity.Model
	TransactionID uint            `json:"publicTxn,string" gorm:"column:archive_ref"`
	Amount        decimal.Decimal `json:"creditAmount" gorm:"column:exact_amount;type:decimal(36,18)"`
	OccurredAt    time.Time       `json:"eventWhen" gorm:"column:event_time;type:datetime(6)"`
	Bucket        string          `json:"bucketCode" gorm:"column:bucket_key"`
}

func (*readPoolLedger) TableName() string { return "core_manage_read_pool_ledger" }

func (r *readPoolLedger) NewModel() { r.Model = entity.NewModel() }

type readPoolLedgerOwner struct {
	*manage.ManageService[readPoolLedger]
	action                      *oltp.MySQL
	searchEntered, searchResume chan struct{}
	viewEntered, viewResume     chan struct{}
}

func (*readPoolLedgerOwner) Routers() []st.IRouter { return nil }

func (o *readPoolLedgerOwner) GetList() interface{} {
	return entity.NewModelList[readPoolLedger](o.action)
}

func (*readPoolLedgerOwner) ViewFieldModel(_ interface{}, field *view.FieldModel) {
	if field.PropField == "OccurredAt" {
		field.DataTimeType.SetTime(true)
	}
}

func (o *readPoolLedgerOwner) DoAfter(sender interface{}, req st.IRequest) (interface{}, error) {
	sender.(*manage.View[readPoolLedger]).Model.ViewField("Bucket").ComBoxValue(9, "仅本请求")
	if req.GetTraceId() == "view-A" {
		close(o.viewEntered)
		<-o.viewResume
	}
	return nil, nil
}

func (o *readPoolLedgerOwner) SearchBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	if req.GetTraceId() == "search-A" {
		close(o.searchEntered)
		<-o.searchResume
	}
	search := sender.(*manage.Search[readPoolLedger])
	if search.View != nil && search.View.ViewField("Bucket").ComVtp != nil {
		return nil, errors.New("Search 读到了 View 请求的选项"), true
	}
	return nil, nil, false
}

func manageReadPoolMySQL(t *testing.T) (*oltp.MySQL, *atomic.Int64) {
	t.Helper()
	value := os.Getenv("CORE_TEST_MANAGE_MYSQL_PORT")
	if value == "" {
		t.Skip("设置 CORE_TEST_MANAGE_MYSQL_PORT 以接入专用的本地 MySQL 夹具")
	}
	port, err := strconv.Atoi(value)
	require.NoError(t, err)
	action := oltp.NewMySQL(&oltp.Config{
		Host: "127.0.0.1", Port: port, Database: "core_manage_fixture", Username: "core_manage_fixture",
		Password: os.Getenv("CORE_TEST_MANAGE_MYSQL_PASSWORD"), Charset: "utf8mb4", ParseTime: true, Loc: "UTC",
		MaxIdleConns: 4, MaxOpenConns: 8,
	})
	model := &readPoolLedger{}
	model.NewModel()
	require.NoError(t, action.HasTable(model))
	db, err := action.GetDB()
	require.NoError(t, err)
	var queries atomic.Int64
	const callback = "core:manage_fixture_query_count"
	count := func(tx *gorm.DB) {
		if tx.Statement.Table == model.TableName() {
			queries.Add(1)
		}
	}
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, count))
	require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, count))
	t.Cleanup(func() {
		_ = db.Callback().Query().Remove(callback)
		_ = db.Callback().Row().Remove(callback)
	})
	return action, &queries
}

func TestManageSearchPoolMySQL(t *testing.T) {
	action, queries := manageReadPoolMySQL(t)
	const firstID = 1<<53 + 1
	amount := decimal.RequireFromString("123456789012345678.123456789012345678")
	stamp := time.Date(2026, time.November, 25, 7, 2, 3, 456789000, time.UTC)
	for i, bucket := range []string{"A", "B", "A"} {
		id := uint(firstID + i)
		row := &readPoolLedger{TransactionID: id, Amount: amount.Add(decimal.New(int64(i), -18)),
			OccurredAt: stamp.Add(time.Duration(i) * time.Second), Bucket: bucket}
		row.NewModel()
		row.SetID(id)
		row.SetHashcode(fmt.Sprint(id))
		require.NoError(t, action.Insert(row))
		t.Cleanup(func() { require.NoError(t, action.Delete(row)) })
	}
	owner := &readPoolLedgerOwner{action: action,
		searchEntered: make(chan struct{}), searchResume: make(chan struct{}),
		viewEntered: make(chan struct{}), viewResume: make(chan struct{}),
	}
	owner.ManageService = manage.NewManageService[readPoolLedger](owner)
	search := readPoolRoute(owner.Search, "search")
	viewRoute := readPoolRoute(owner.View, "view")
	query := func(trace, body string) st.IResponse {
		return search.Exec(readPoolRequest(search, trace, "en-US", body))
	}
	assertRow := func(t *testing.T, resp st.IResponse, id uint, total int64) *readPoolLedger {
		t.Helper()
		require.True(t, resp.GetSuccess(), "%v", resp.GetError())
		table := resp.GetData().(*view.TableData)
		require.Equal(t, total, table.Total)
		rows := table.Rows.([]*readPoolLedger)
		require.Len(t, rows, 1)
		require.Equal(t, id, rows[0].TransactionID)
		serialized, err := json.Marshal(rows[0])
		require.NoError(t, err)
		require.Contains(t, string(serialized), fmt.Sprintf(`"publicTxn":"%d"`, id))
		return rows[0]
	}
	byID := func(id uint) string {
		return fmt.Sprintf(`{"page":1,"size":1,"whereList":[{"name":"TransactionID","value":"%d"}]}`, id)
	}
	t.Run("Search 无需先调用 View", func(t *testing.T) {
		before := queries.Load()
		body := fmt.Sprintf(`{"page":1,"size":1,"whereList":[{"name":"publicTxn","value":"%d"},{"name":"creditAmount","value":"%s"},{"name":"eventWhen","value":"%s"}]}`,
			firstID, amount.String(), stamp.Format("2006-01-02 15:04:05.000000"))
		row := assertRow(t, query("typed", body), firstID, 1)
		require.True(t, amount.Equal(row.Amount))
		require.True(t, stamp.Equal(row.OccurredAt))
		require.Equal(t, int64(2), queries.Load()-before, "分页查询仅执行原有 COUNT 和 SELECT")
	})
	t.Run("不同查询同时借用并延后读取结果", func(t *testing.T) {
		finished := make(chan st.IResponse, 1)
		go func() { finished <- query("search-A", byID(firstID)) }()
		<-owner.searchEntered
		b := query("search-B", byID(firstID+1))
		close(owner.searchResume)
		a := <-finished
		assertRow(t, a, firstID, 1)
		assertRow(t, b, firstID+1, 1)
	})
	t.Run("View 与 Search 并发保持分页及动态选项隔离", func(t *testing.T) {
		finished := make(chan st.IResponse, 1)
		go func() { finished <- viewRoute.Exec(readPoolRequest(viewRoute, "view-A", "zh-CN", "")) }()
		<-owner.viewEntered
		result := query("page", `{"page":2,"size":1,"whereList":[{"name":"bucketCode","value":"A"}],"sortList":[{"name":"ID"}]}`)
		close(owner.viewResume)
		vm := <-finished
		assertRow(t, result, firstID+2, 2)
		require.True(t, vm.GetSuccess(), "%v", vm.GetError())
		require.Equal(t, map[int]string{9: "仅本请求"}, vm.GetData().(*view.ViewModel).ViewField("Bucket").ComVtp.Items)
	})
	t.Run("并发执行 MySQL 精确查询", func(t *testing.T) {
		type answer struct {
			id       uint
			response st.IResponse
		}
		const count = 12
		start := make(chan struct{})
		answers := make(chan answer, count)
		for i := range count {
			id := uint(firstID + i%3)
			go func() {
				<-start
				answers <- answer{id: id, response: query("parallel", byID(id))}
			}()
		}
		before := queries.Load()
		close(start)
		results := make([]answer, count)
		for i := range results {
			results[i] = <-answers
		}
		for _, answer := range results {
			assertRow(t, answer.response, answer.id, 1)
		}
		require.Equal(t, int64(2*count), queries.Load()-before)
	})
}
