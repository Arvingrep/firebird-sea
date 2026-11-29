// travel_batch6_test.go 是 travel 批次6（#375）资金写 11 个 action 的 L1 用例。
// 写路径按 #355 只做 L1：门禁 / 参数错误 / 关键 SQL 形态 / 成功响应包装。
package travel

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/arvingrep/firebird-sea/services/api-go/internal/ajax"
)

func newBatch6Service(t *testing.T, uid int64, info any) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("batch6 expectations not met: %v", err)
		}
	})
	svc, err := New(Dep{
		DB:          db,
		TablePrefix: "huoniao_",
		MemberDetail: func(req *ajax.Request) ajax.Response {
			return ajax.Response{State: ajax.StateOK, Info: info}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if uid > 0 {
		svc.ident = fakeIdentity{uid: uid}
	}
	return svc, mock
}

func TestBatch6Registered(t *testing.T) {
	svc, _ := newBatch6Service(t, -1, map[string]any{})
	router := ajax.NewRouter(func(string) {})
	Register(router, svc)
	for _, action := range []string{"deal", "pay", "sweepcode", "paySuccess", "operOrder",
		"refund", "refundPay", "refuseRefund", "useQuan", "cancelQuan", "receipt"} {
		if got := serveParams(t, svc, action, url.Values{"id": {"0"}}); got == "404 page not found\n" {
			t.Fatalf("action %s 未注册", action)
		}
	}
}

func TestBatch6Gates(t *testing.T) {
	cases := []struct {
		name   string
		action string
		params url.Values
		uid    int64
		info   map[string]any
		want   string
	}{
		{"deal 未登录", "deal", url.Values{}, -1, map[string]any{}, `{"state":101,"info":"登录超时，请重新登录！"}`},
		{"deal 员工", "deal", url.Values{}, 1, map[string]any{"is_staff": 1}, `{"state":101,"info":"员工账号不可以下单，如需购买请使用普通账号提交！"}`},
		{"pay 员工", "pay", url.Values{}, 1, map[string]any{"is_staff": 1}, `{"state":101,"info":"员工账号不可以下单，如需购买请使用普通账号提交！"}`},
		{"operOrder 未登录", "operOrder", url.Values{}, -1, map[string]any{}, `{"state":101,"info":"登录超时，请重新登录！"}`},
		{"operOrder 空 id", "operOrder", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"格式错误"}`},
		{"refund 空 id", "refund", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"格式错误"}`},
		{"refund 未登录", "refund", url.Values{"id": {"1"}}, -1, map[string]any{}, `{"state":101,"info":"登录超时，请重新登录！"}`},
		{"refundPay 空 id", "refundPay", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"格式错误"}`},
		{"refuseRefund 空 id", "refuseRefund", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"格式错误"}`},
		{"useQuan 商家权限", "useQuan", url.Values{"codes": {"123"}}, 1,
			map[string]any{"userType": 2}, `{"state":101,"info":"商家权限验证失败！"}`},
		{"useQuan 空 codes", "useQuan", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"请输入要消费的旅游券密码！"}`},
		{"cancelQuan 空 ids", "cancelQuan", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"请输入要消费的旅游券密码！"}`},
		{"cancelQuan 未登录", "cancelQuan", url.Values{"ids": {"1"}}, -1, map[string]any{}, `{"state":101,"info":"登录超时，请重新登录！"}`},
		{"receipt 空 id", "receipt", url.Values{}, 1, map[string]any{}, `{"state":101,"info":"格式错误"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newBatch6Service(t, tc.uid, tc.info)
			if got := serveParams(t, svc, tc.action, tc.params); got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestOperOrderCancelRefund(t *testing.T) {
	svc, mock := newBatch6Service(t, 1, map[string]any{})
	mock.ExpectQuery("SELECT `id`, `userid`, `refundtorderstate` FROM `huoniao_travel_order` WHERE `id` = 7").
		WillReturnRows(sqlmock.NewRows([]string{"id", "userid", "refundtorderstate"}).AddRow("7", "1", "2"))
	mock.ExpectExec("UPDATE `huoniao_travel_order` SET `ret-date` = 0, `refundtorderstate` = 0, `orderstate` = \\?, `ret-state` = 0 WHERE `id` = 7").
		WithArgs("2").WillReturnResult(sqlmock.NewResult(0, 1))
	got := serveParams(t, svc, "operOrder", url.Values{"id": {"7"}, "oper": {"cancelrefund"}})
	if got != `{"state":100,"info":"提交成功！"}` {
		t.Fatalf("got %s", got)
	}
}

func TestOperOrderCancelRefundNotFound(t *testing.T) {
	svc, mock := newBatch6Service(t, 1, map[string]any{})
	mock.ExpectQuery("SELECT `id`, `userid`, `refundtorderstate` FROM `huoniao_travel_order` WHERE `id` = 9").
		WillReturnRows(sqlmock.NewRows([]string{"id", "userid", "refundtorderstate"}))
	got := serveParams(t, svc, "operOrder", url.Values{"id": {"9"}, "oper": {"cancelrefund"}})
	if got != `{"state":101,"info":"订单不存在，或已经删除！"}` {
		t.Fatalf("got %s", got)
	}
}

func TestRefundApplyStates(t *testing.T) {
	for _, tc := range []struct{ kefu, want string }{{"0", "8"}, {"1", "10"}} {
		svc, mock := newBatch6Service(t, 1, map[string]any{})
		mock.ExpectQuery("FROM `huoniao_travel_order` o LEFT JOIN `huoniao_travel_store`").
			WillReturnRows(sqlmock.NewRows([]string{"id", "ordernum", "orderstate", "uid"}).AddRow("7", "TT1", "2", "9"))
		mock.ExpectExec("UPDATE `huoniao_travel_order` SET `refundtorderstate` = \\?, `orderstate` = \\?, `ret-state` = 1").
			WithArgs("2", tc.want, sqlmock.AnyArg(), "5", "note", sqlmock.AnyArg(), "7").
			WillReturnResult(sqlmock.NewResult(0, 1))
		got := serveParams(t, svc, "refund", url.Values{"id": {"7"}, "type": {"5"}, "content": {"note"}, "kefu": {tc.kefu}})
		if got != `{"state":100,"info":"操作成功！"}` {
			t.Fatalf("kefu=%s got %s", tc.kefu, got)
		}
	}
}

func TestRefuseRefundBugFaithful(t *testing.T) {
	svc, mock := newBatch6Service(t, 1, map[string]any{})
	mock.ExpectQuery("FROM `huoniao_travel_order` o LEFT JOIN `huoniao_travel_store`").
		WillReturnRows(sqlmock.NewRows([]string{"id", "ordernum", "userid", "refundtorderstate"}).
			AddRow("7", "TT1", "2", "3"))
	mock.ExpectExec("UPDATE `huoniao_travel_order` SET `ret-state` = 0, `orderstate` = '', `ret-ok-date` = \\?, `status` = '1' WHERE `id` = \\?").
		WithArgs(sqlmock.AnyArg(), "7").WillReturnResult(sqlmock.NewResult(0, 1))
	// homemaking[9][103] 语言包缺键 → PHP null → 102 No data!
	if got := serveParams(t, svc, "refuseRefund", url.Values{"id": {"7"}}); got != `{"state":102,"info":"No data!"}` {
		t.Fatalf("got %s", got)
	}
}

func TestReceiptNoOrder(t *testing.T) {
	svc, mock := newBatch6Service(t, 1, map[string]any{})
	mock.ExpectQuery("FROM `huoniao_travel_order` o WHERE o.`id` = \\? AND o.`orderstate` = 1").
		WithArgs("7").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if got := serveParams(t, svc, "receipt", url.Values{"id": {"7"}}); got != `{"state":101,"info":"操作失败，请核实订单状态后再操作！"}` {
		t.Fatalf("got %s", got)
	}
}

func TestPaySuccessEmptyParam(t *testing.T) {
	svc, _ := newBatch6Service(t, -1, map[string]any{})
	if got := serveParams(t, svc, "paySuccess", url.Values{}); got != `{"state":102,"info":"No data!"}` {
		t.Fatalf("got %s", got)
	}
}

func TestCurrencyHelpers(t *testing.T) {
	if got := getJifenTravel(50.99); got != 50.99 {
		t.Fatalf("getJifenTravel = %v", got)
	}
	if got := mathFloor2(1.239); got != 1.23 {
		t.Fatalf("mathFloor2 = %v", got)
	}
	if !mysqlNumericExpr("3+0") || mysqlNumericExpr("1 OR 1=1") {
		t.Fatal("mysqlNumericExpr 白名单异常")
	}
	if numericSQL("1+2") != "1+2" || numericSQL("1 OR 1=1") != "0" {
		t.Fatal("numericSQL 降级异常")
	}
}

var _ = sql.ErrNoRows

// —— 写路径 L1：关键资金分支的 SQL/参数断言 ——

func newBatch6Tracked(t *testing.T, uid int64, info map[string]any) (*Service, sqlmock.Sqlmock, *[]string) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("batch6 tracked expectations not met: %v", err)
		}
	})
	inner, ok := mock.(driver.Conn)
	if !ok {
		t.Fatalf("sqlmock 未实现 driver.Conn")
	}
	log := &[]string{}
	svc, err := New(Dep{
		DB: func() *sql.DB {
			d := sql.OpenDB(&recorderConnector{inner: inner, log: log})
			d.SetMaxOpenConns(1)
			return d
		}(),
		TablePrefix: "huoniao_",
		MemberDetail: func(req *ajax.Request) ajax.Response {
			return ajax.Response{State: ajax.StateOK, Info: info}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if uid > 0 {
		svc.ident = fakeIdentity{uid: uid}
	}
	return svc, mock, log
}

func hasSQL(log *[]string, needle string) bool {
	for _, q := range *log {
		if strings.Contains(q, needle) {
			return true
		}
	}
	return false
}

func TestPaySuccessWritesUsePayOrderLog(t *testing.T) {
	svc, mock, log := newBatch6Tracked(t, 1, map[string]any{"id": "1", "point": "10", "money": "20"})
	mock.ExpectQuery("SELECT `id`, `userid`, `point`, `balance`, `payprice`, `paydate`, `proid`, `procount`, `orderprice`, `type`, `walktime`, `departuretime` FROM `huoniao_travel_order`").
		WithArgs("TT1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "userid", "point", "balance", "payprice", "paydate", "proid", "procount", "orderprice", "type", "walktime", "departuretime"}).
			AddRow("7", "1", "5", "10", "20", "0", "3", "2", "100", "3", "0", "0"))
	mock.ExpectQuery("SELECT `id`, `title`, `hotelid` FROM `huoniao_travel_hotelroom`").
		WillReturnRows(sqlmock.NewRows([]string{"id", "title", "hotelid"}).AddRow("3", "房间", "9"))
	// paySuccess 内部 detailCall(s.hotelDetail) 会查 hotel 主表；返回空行走 no-data，
	// 否则这条未预期查询会在 ordered 模式下打乱后续所有写 Expect 的对齐。
	mock.ExpectQuery("SELECT `id`, `title`, `userid`, `company`, `pics`, `price`.*FROM `huoniao_travel_hotel`").
		WillReturnRows(sqlmock.NewRows([]string{"id", "title", "userid", "company", "pics", "price"}))
	mock.ExpectExec("UPDATE `huoniao_travel_order` SET `orderstate` = 1").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "TT1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_travel_hotelroom` SET `valid` = 1").
		WithArgs("3").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_member` SET `point` = `point` -").
		WithArgs("5", "1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO `huoniao_member_point`").
		WithArgs("1", "5", "支付旅游订单TT1", sqlmock.AnyArg(), "10").
		WillReturnResult(sqlmock.NewResult(1, 1))
	// money 分支（ubalance=10>0）：扣余额、加冻结（totalPrice=ubalance=10）、
	// 查 pay_log.id、写 money 流水。全部带金额断言——写错金额会让 Expect 失配，
	// sqlmock 返回 error， ExpectationsWereMet 随即报错，不再「吞错误假绿」。
	mock.ExpectExec("UPDATE `huoniao_member` SET `money` = `money` -").
		WithArgs("10", "1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_member` SET `freeze` = `freeze` +").
		WithArgs(float64(10), "1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT `id` FROM `huoniao_pay_log` WHERE `body` = \\? AND `state` = 1").
		WithArgs("TT1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("55"))
	mock.ExpectExec("INSERT INTO `huoniao_member_money`").
		WithArgs(sqlmock.AnyArg(), float64(10), "支付旅游订单TT1", sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "TT1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO `huoniao_travelquan`").
		WithArgs("7", sqlmock.AnyArg(), sqlmock.AnyArg(), "0").
		WillReturnResult(sqlmock.NewResult(1, 1))
	got := serveParams(t, svc, "paySuccess", url.Values{"ordernum": {"TT1"}, "paytype": {"point,money"}})
	if got != `{"state":102,"info":"No data!"}` {
		t.Fatalf("got %s", got)
	}
	for _, needle := range []string{
		"UPDATE `huoniao_travel_order` SET `orderstate` = 1",
		"UPDATE `huoniao_travel_hotelroom` SET `valid` = 1",
		"UPDATE `huoniao_member` SET `money` = `money` -",
		"UPDATE `huoniao_member` SET `freeze` = `freeze` +",
		"INSERT INTO `huoniao_member_money`",
		"INSERT INTO `huoniao_travelquan`",
	} {
		if !hasSQL(log, needle) {
			t.Fatalf("paySuccess 缺少关键 SQL: %s", needle)
		}
	}
}

func TestRefundPayBonusLiteral(t *testing.T) {
	svc, mock, log := newBatch6Tracked(t, 9, map[string]any{"id": "9", "is_staff": 0, "money": "0", "point": "0", "bonus": "7"})
	cols := []string{"id", "ordernum", "point", "proid", "type", "balance", "payprice", "paytype", "procount", "userid"}
	mock.ExpectQuery("SELECT o.`id`, o.`ordernum`, o.`point`, o.`proid`, o.`type`, o.`balance`, o.`payprice`, o.`paytype`, o.`procount`, o.`userid` FROM `huoniao_travel_order` o LEFT JOIN `huoniao_travel_store`").
		WithArgs("7", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows(cols).AddRow("7", "TT1", "0", "3", "1", "0", "5", "huoniao_bonus", "1", "1"))
	// type=1 先回退门票销量（sale = sale - procount=1, proid=3）；此前缺此
	// Expect，UPDATE 被 sqlmock 拒绝且错误被吞，测试假绿。
	mock.ExpectExec("UPDATE `huoniao_travel_ticketinfo` SET `sale` = `sale` - 1").
		WithArgs("3").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_travel_order` SET `ret-state` = 0, `orderstate` = 9").
		WillReturnResult(sqlmock.NewResult(0, 1))
	// bonus 分支（money=balance0+payprice5=5）：加消费金 +5 带金额断言；
	// 之前缺此 Expect，UPDATE 被 sqlmock 拒绝且错误被吞，测试假绿。
	mock.ExpectExec("UPDATE `huoniao_member` SET `bonus` = `bonus` +").
		WithArgs("5", "1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO `huoniao_member_bonus`").
		WithArgs("1", "5", "旅游订单退回(消费金退款:5)：TT1", sqlmock.AnyArg(), "7").
		WillReturnResult(sqlmock.NewResult(1, 1))
	got := serveParams(t, svc, "refundPay", url.Values{"id": {"7"}})
	if got != `{"state":100,"info":"退款成功！"}` {
		t.Fatalf("got %s", got)
	}
	if !hasSQL(log, "UPDATE `huoniao_member` SET `bonus` = `bonus` +") {
		t.Fatal("bonus 分支缺少 UPDATE member.bonus")
	}
}

func TestCancelQuanSQLStringOffset(t *testing.T) {
	svc, mock, log := newBatch6Tracked(t, 9, map[string]any{"id": "9", "money": "100", "freeze": "0"})
	// cityID=0：cityCommissionTravel 查 site_city.config 落空 → 默认 15%；
	// SQL 错误串的 "{" 列值使 orderprice=fee=net=0。所有写操作全部 Expect 并断言
	// 金额，避免「未 mock 的写被 sqlmock 拒绝、错误被吞、测试假绿」。
	mock.ExpectQuery("SELECT `config` FROM `huoniao_site_city` WHERE `cid` = \\?").
		WillReturnRows(sqlmock.NewRows([]string{"config"}))
	mock.ExpectQuery("SELECT q.`cardnum`, o.`id`, o.`orderprice`, o.`userid`, o.`balance`, o.`payprice` FROM `huoniao_travelquan` q").
		WithArgs("7").
		WillReturnError(errors.New("SQLSTATE[42S22]: Column not found: 'uid'"))
	mock.ExpectExec("UPDATE `huoniao_member` SET `money` = `money` -").
		WithArgs("0", "9").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_site_city` SET `money` = `money` -").
		WithArgs("0", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO `huoniao_member_money`").
		WithArgs("9", "0", "撤消旅游券：{", sqlmock.AnyArg(), "100").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE `huoniao_travelquan` SET `usedate` = 0").
		WithArgs("7").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_travel_order` SET `orderstate` = 1").
		WithArgs("{").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `huoniao_member` SET `freeze` = `freeze` +").
		WithArgs("0", "{").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO `huoniao_member_money`").
		WithArgs("{", "0", "旅游券撤消后冻结：{", sqlmock.AnyArg(), "0").
		WillReturnResult(sqlmock.NewResult(1, 1))
	got := serveParams(t, svc, "cancelQuan", url.Values{"ids": {"7"}})
	if got != `{"state":100,"info":"操作成功！"}` {
		t.Fatalf("got %s", got)
	}
	for _, needle := range []string{
		"UPDATE `huoniao_member` SET `money` = `money` -",
		"UPDATE `huoniao_travelquan` SET `usedate` = 0",
		"UPDATE `huoniao_travel_order` SET `orderstate` = 1",
		"UPDATE `huoniao_member` SET `freeze` = `freeze` +",
	} {
		if !hasSQL(log, needle) {
			t.Fatalf("cancelQuan 缺少关键 SQL: %s", needle)
		}
	}
}

func TestCreatePayFormEarlyDie(t *testing.T) {
	svc, _, log := newBatch6Tracked(t, 1, map[string]any{"id": "1"})
	req := &ajax.Request{Service: "travel", Action: "sweepcode",
		Params:        url.Values{"ordernum": {"TT1"}, "paytype": {"__missing__"}},
		ParamsEscaped: url.Values{"ordernum": {"TT1"}, "paytype": {"__missing__"}}}
	_, raw := svc.createPayForm(req, "TT1", 50, "__missing__", "扫码支付", 0)
	if raw == nil || raw.Body != "支付方式不存在，002！" {
		t.Fatalf("raw = %+v", raw)
	}
	if hasSQL(log, "DELETE FROM `huoniao_pay_log`") || hasSQL(log, "INSERT INTO `huoniao_pay_log`") {
		t.Fatal("支付失败路径不应写 pay_log")
	}
}

// TestDealHotelSpecialtimeNumericTimestamp 回归 R7 P2：hotel specialtime 的
// stime/etime 是数字时间戳时，PHP GetMkTime 原样返回；若误用 getMkTimeCalc
// 当日期解析则区间不命中，price 会退化为 yprice=100。断言 payprice=50 区分两者。
func TestDealHotelSpecialtimeNumericTimestamp(t *testing.T) {
	svc, mock, _ := newBatch6Tracked(t, 1, map[string]any{"id": "1", "is_staff": 0, "point": "0", "money": "0"})
	// a:1:{i:0;a:3:{s:5:"stime";s:10:"1699999999";s:5:"etime";s:10:"1700000001";s:5:"price";s:2:"50";}}
	special := `a:1:{i:0;a:3:{s:5:"stime";s:10:"1699999999";s:5:"etime";s:10:"1700000001";s:5:"price";s:2:"50";}}`
	cols := []string{"id", "title", "hotelid", "price", "specialtime"}
	mock.ExpectQuery("SELECT `id`, `title`, `hotelid`, `price`, `specialtime` FROM `huoniao_travel_hotelroom`").
		WithArgs().
		WillReturnRows(sqlmock.NewRows(cols).AddRow("3", "房间", "9", "100", special))
	// paySuccess 内部 detailCall(hotelDetail) 查询走空行
	mock.ExpectQuery("FROM `huoniao_travel_hotel`").
		WillReturnRows(sqlmock.NewRows([]string{"id", "title"}))
	// INSERT travel_order：orderprice=float64(50)、payprice="50"（特价），
	// 若把数字时间戳当日期解析则退化为 yprice=100，断言区分两者。
	mock.ExpectExec("INSERT INTO `huoniao_travel_order`").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), 3, sqlmock.AnyArg(), sqlmock.AnyArg(), 1,
			sqlmock.AnyArg(), sqlmock.AnyArg(), float64(50), "50", 3,
			sqlmock.AnyArg(), int64(1700000000), sqlmock.AnyArg(), int64(1700086400),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	got := serveParams(t, svc, "deal", url.Values{
		"type": {"3"}, "proid": {"3"}, "procount": {"1"},
		"walktime": {"1700000000"}, "departuretime": {"1700086400"},
	})
	// ordernum 随机，无法整串比对；断言 state=100 且 order_amount 是特价 50.00。
	if !strings.Contains(got, `"state":100`) || !strings.Contains(got, `"order_amount":"50.00"`) {
		t.Fatalf("deal 响应 = %s（应 state=100 且特价 50.00）", got)
	}
}

// TestDealUnknownTypeContinuesToInsert 回归 R9 P2：PHP deal 的 if/elseif(1..4)
// 无 else，未知 type 不拦，继续 INSERT 失败返回「下单失败」。Go 曾加 default 门禁
// 返回「门票信息不存在」，偏离 PHP。断言 type=99 走到 INSERT 并吞失败。
func TestDealUnknownTypeContinuesToInsert(t *testing.T) {
	svc, mock, _ := newBatch6Tracked(t, 1, map[string]any{"id": "1", "is_staff": 0, "point": "0", "money": "0"})
	mock.ExpectExec("INSERT INTO `huoniao_travel_order`").
		WithArgs(sqlmock.AnyArg(), "", 1, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "0", 99, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "0").
		WillReturnError(errors.New("insert failed"))
	got := serveParams(t, svc, "deal", url.Values{
		"type": {"99"}, "proid": {"1"}, "procount": {"1"},
	})
	if got != `{"state":101,"info":"下单失败"}` {
		t.Fatalf("deal type=99 响应 = %s（应走到 INSERT 失败「下单失败」）", got)
	}
}
