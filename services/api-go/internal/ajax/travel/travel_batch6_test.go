// travel_batch6_test.go 是 travel 批次6（#375）资金写 11 个 action 的 L1 用例。
// 写路径按 #355 只做 L1：门禁 / 参数错误 / 关键 SQL 形态 / 成功响应包装。
package travel

import (
	"database/sql"
	"net/url"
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
