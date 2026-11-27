package adapter

import (
	"errors"
	"sync"

	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"
)

func GetGlobalSqliteInstance(name string) *oltp.Sqlite {
	return oltp.GetSharedSqliteInstance(name)
}

type DefaultAdapter struct {
	mu            sync.RWMutex
	isTansaction  bool                       //是否开启事务
	localdbs      map[string]types.IDataBase //当前操作的数据库集合
	readDBs       map[string]types.IDataBase //读数据库
	writeDB       map[string]types.IDataBase //写数据库
	manageDB      map[string]types.IDataBase //管理数据库
	saveType      types.SaveType             //保存类型
	IsCreateTable bool                       //是否创建表,该参数只能远程库有效，当为true时，表不存在,会获取ManageType连接，创建表或者修改表结构增加列
	currentDB     []types.IDataBase          //当前操作的数据库
	IsLog         bool                       //是否打印日志
}

var (
	defaultAda     *DefaultAdapter
	defaultAdaOnce sync.Once
)

func NewDefaultAdapter() *DefaultAdapter {
	defaultAdaOnce.Do(func() {
		defaultAda = &DefaultAdapter{
			isTansaction: false,
			localdbs:     make(map[string]types.IDataBase),
			readDBs:      make(map[string]types.IDataBase),
			writeDB:      make(map[string]types.IDataBase),
			manageDB:     make(map[string]types.IDataBase),
			saveType:     0,
			IsLog:        false,
		}
	})
	return defaultAda
}

func NewCustomAdapter(saveType int) *DefaultAdapter {
	return &DefaultAdapter{
		isTansaction:  false,
		localdbs:      make(map[string]types.IDataBase),
		readDBs:       make(map[string]types.IDataBase),
		writeDB:       make(map[string]types.IDataBase),
		manageDB:      make(map[string]types.IDataBase),
		IsCreateTable: true,
		saveType:      types.SaveType(saveType),
	}
}

func getIDBName(item interface{}) (types.IDBName, error) {
	if idb, ok := item.(types.IDBName); ok {
		return idb, nil
	}
	return nil, errors.New("item is not IDBName")
}
func GetDefalueLocalDB(name string) types.IDataBase {
	ada := NewDefaultAdapter()
	ada.mu.Lock()
	defer ada.mu.Unlock()
	if db, exists := ada.localdbs[name]; exists {
		return db
	}
	sl := oltp.NewSqlite()
	sl.IsLog = ada.IsLog
	sl.Name = name
	ada.localdbs[name] = sl

	return sl
}
func (own *DefaultAdapter) getLocalDB(model interface{}) (types.IDataBase, error) {
	if utils.IsArray(model) {
		model = utils.NewArrayItem(model)
	}
	idb, err := getIDBName(model)
	if err != nil {
		return nil, err
	}
	name := idb.GetLocalDBName()

	//  使用全局实例而不是创建新的
	instance := GetGlobalSqliteInstance(name)

	//  只在第一次时检查表
	own.mu.Lock()
	_, exists := own.localdbs[name]
	if !exists {
		if !config.IsServerInitializing() {
			own.mu.Unlock()
			err = instance.HasTable(model)
			if err != nil {
				return nil, err
			}
			own.mu.Lock()
		}
		own.localdbs[name] = instance
		logx.Infof(" 绑定全局Sqlite实例到适配器: %s", name)
	}
	own.mu.Unlock()

	return instance, err
}
func (own *DefaultAdapter) getMapDB(name string, conncettype types.DBConnectType) (types.IDataBase, error) {
	own.mu.RLock()
	defer own.mu.RUnlock()
	if conncettype == types.ReadAndWriteType {
		if idb, ok := own.writeDB[name]; ok {
			return idb, nil
		}
	}
	if conncettype == types.OnlyReadType {
		if idb, ok := own.readDBs[name]; ok {
			return idb, nil
		}
	}
	if conncettype == types.ManageType {
		if idb, ok := own.manageDB[name]; ok {
			return idb, nil
		}
	}
	return nil, nil
}

func (own *DefaultAdapter) getRemoteDB(model interface{}, connecttype types.DBConnectType) (types.IDataBase, error) {
	if utils.IsArray(model) {
		model = utils.NewArrayItem(model)
	}
	idbn, err := getIDBName(model)
	if err != nil {
		return nil, err
	}
	name := idbn.GetRemoteDBName()
	db, err := own.getMapDB(name, connecttype)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, errors.New("remote database is not configured")
	}
	return db, nil
}

func (own *DefaultAdapter) Load(item *types.SearchItem, result interface{}) error {
	dbs, err := own.getdb(item.Model)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Load(item, result); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) Raw(sql string, data interface{}) error {
	dbs, err := own.getdb(data)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Raw(sql, data); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) Exec(sql string, data interface{}) error {
	dbs, err := own.getdb(data)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Exec(sql, data); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) GetModelDB(model interface{}) (interface{}, error) {
	return own.getdb(model)
}
func (own *DefaultAdapter) Transaction() error {
	own.mu.Lock()
	own.isTansaction = true
	own.mu.Unlock()
	return nil
}

func (own *DefaultAdapter) Insert(data interface{}) error {
	dbs, err := own.getdb(data)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Insert(data); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) Update(data interface{}) error {
	dbs, err := own.getdb(data)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Update(data); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) Delete(data interface{}) error {
	dbs, err := own.getdb(data)
	if err != nil {
		return err
	}
	own.mu.Lock()
	own.currentDB = dbs
	own.mu.Unlock()
	for _, db := range dbs {
		if err = db.Delete(data); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) getdb(data interface{}) ([]types.IDataBase, error) {
	own.mu.RLock()
	saveType := own.saveType
	inTx := own.isTansaction
	own.mu.RUnlock()

	dbs := make([]types.IDataBase, 0)
	if saveType == types.OnlyLocal || saveType == types.LocalAndRemote {
		ldb, err := own.getLocalDB(data)
		if err != nil {
			return nil, err
		}
		if inTx {
			ldb.Transaction()
		}
		dbs = append(dbs, ldb)
		if saveType == types.OnlyLocal {
			return dbs, nil
		}
	}
	if saveType == types.OnlyRemote || saveType == types.LocalAndRemote {
		rdb, err := own.getRemoteDB(data, 0)
		if err != nil {
			return nil, err
		}
		if inTx {
			rdb.Transaction()
		}
		dbs = append(dbs, rdb)
		if saveType == types.OnlyRemote {
			return dbs, nil
		}
	}
	return dbs, nil
}
func (own *DefaultAdapter) Commit() error {
	own.mu.Lock()
	if !own.isTansaction {
		own.mu.Unlock()
		return nil
	}
	own.isTansaction = false
	dbs := append([]types.IDataBase(nil), own.currentDB...)
	own.mu.Unlock()

	for _, db := range dbs {
		if err := db.Commit(); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) Rollback() error {
	own.mu.Lock()
	if !own.isTansaction {
		own.mu.Unlock()
		return nil
	}
	own.isTansaction = false
	dbs := append([]types.IDataBase(nil), own.currentDB...)
	own.mu.Unlock()

	for _, db := range dbs {
		if err := db.Rollback(); err != nil {
			return err
		}
	}
	return nil
}
func (own *DefaultAdapter) SetSaveType(saveType types.SaveType) {
	own.mu.Lock()
	own.saveType = saveType
	own.mu.Unlock()
}

func (own *DefaultAdapter) GetRunDB() interface{} {
	own.mu.RLock()
	defer own.mu.RUnlock()
	return own.currentDB
}
