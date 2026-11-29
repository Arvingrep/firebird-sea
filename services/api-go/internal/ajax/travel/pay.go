// pay.go 是 travel 批次6（#375）的 deal / pay / sweepcode / paySuccess。
//
// 来源 webroot/api/handlers/travel.class.php：
//
//	deal       L6295-6632
//	pay        L6801-7056
//	sweepcode  L7060-7203
//	paySuccess L7209-7427（内部调用，无独立 HTTP 入口）
//
// 写路径只做 L1（#355 / #375）。不注册 paySuccess 到路由（PHP 里它虽是 public
// 方法，但 ajax.php 白名单没有该 action；独立调用只在 deal/pay 内部发生）。
package travel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/arvingrep/firebird-sea/services/api-go/internal/ajax"
)

const (
	infoStaffNoOrder     = "员工账号不可以下单，如需购买请使用普通账号提交！"
	infoCountEmpty       = "数量不能为空"
	infoBackAddrEmpty    = "请选择回寄地址"
	infoAddrMissing      = "您已经申请，无需重复提交！"
	infoVisaOwn          = "企业会员不可以购买自己的签证信息"
	infoVisaMissing      = "签证信息不存在"
	infoSaveDBFail       = "保存到数据时发生错误，请检查字段内容！"
	infoSubmitOK         = "提交成功！"
	infoOrderGone        = "订单不存在，或已经删除！"
	infoSaveFail         = "下单失败"
	infoPayWayMissing    = "支付方式不存在，001！"
	infoPayWayMissing2   = "支付方式不存在，002！"
	infoPayConfigMissing = "配置错误，请联系管理员003！"
	infoPayWayChoose     = "请选择支付方式！"
	infoPayAmountBad     = "教育订单" // siteConfig[21][254]，注释里写「订单支付金额…」是源码误导
	infoOrderSubject     = "旅游订单"
	infoScanSubject      = "扫码支付"
	infoTravelIncome     = "旅游收入"
	infoTravelSpend      = "旅游频道消费-"
	infoOrderPointRefund = "旅游订单退款"
	infoPayOrderLog      = "支付旅游订单" // travel[13][34]
	infoTravelRefund     = "旅游消费"
)

// paymentFileExists 对应 createPayForm 的 file_exists(api/payment/$code/$code.php)。
func paymentFileExists(paycode string) bool {
	root := os.Getenv("PHP_ROOT")
	if root == "" || paycode == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(root, "api", "payment", paycode, paycode+".php"))
	return err == nil
}

// execWrite 执行写 SQL（dsqlOper(..., "update") 口径：出错当作失败，不panic）。
func (s *Service) execWrite(ctx context.Context, q string, args ...any) bool {
	if s.db == nil {
		return false
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err == nil
}

// memberField 取会员投影里的字段字符串（getMemberInfo($uid)[$key]）。
func (s *Service) memberField(req *ajax.Request, uid string, key string) string {
	v := s.userInfoOf(req, uid)
	return asString(fieldOf(v, key))
}

// getJifenTravel 复刻 getJifen('travel', $price)：比例缺省 100，
// 先把 price*100 转字符串再 floor，最后除回比例（截断到分，不四舍五入）。
func getJifenTravel(price float64) float64 {
	raw := phpFloatString(price * 100)
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0
	}
	return math.Floor(f) / pointRatio
}

// genCardNum 复刻 genSecret(12, 1)：首位 1-9，其余 0-9。
func genCardNum() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "100000000000"
	}
	var out strings.Builder
	for i, v := range b {
		if i == 0 {
			v = v%9 + 1
		} else {
			v %= 10
		}
		out.WriteByte('0' + v)
	}
	return out.String()
}

// orderDetailURL 复刻 orderDetailUrl('travel', $ordernum)：
// SELECT id → member/orderdetail?module=travel&id=<id>；查不到时 id=0。
func (s *Service) orderDetailURL(ctx context.Context, host, ordernum string) string {
	oid := 0
	if s.db != nil {
		var v sqlNullInt
		_ = s.db.QueryRowContext(ctx,
			"SELECT `id` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", ordernum).Scan(&v)
		if v.Valid {
			oid = int(v.Int64)
		}
	}
	return s.urlOfRaw(ctx, host, "service", "member", "type", "user",
		"template", "orderdetail", "module", "travel", "id", strconv.Itoa(oid))
}

type sqlNullInt struct {
	Int64 int64
	Valid bool
}

func (n *sqlNullInt) Scan(v any) error {
	if v == nil {
		n.Valid = false
		return nil
	}
	switch x := v.(type) {
	case int64:
		n.Int64, n.Valid = x, true
	case []byte:
		i, err := strconv.ParseInt(string(x), 10, 64)
		n.Int64, n.Valid = i, err == nil
		return err
	case string:
		i, err := strconv.ParseInt(x, 10, 64)
		n.Int64, n.Valid = i, err == nil
		return err
	}
	n.Valid = false
	return nil
}

// createPayForm 复刻 createPayForm() 在 travel 调用点的可见行为。
// createtype=1 只组订单数组（但仍写 pay_log），createtype=0 在本地 site_payment
// 空环境下 die「支付方式不存在，001！」；paytype 为空且 createtype=0 则 die 003。
func (s *Service) createPayForm(req *ajax.Request, ordernum string, price float64,
	paytype, subject string, createtype int) (any, *ajax.Raw) {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	host := reqHost(req)
	if ordernum == "" || (price == 0 && createtype != 1) ||
		(paytype == "" && createtype != 1) {
		return nil, &ajax.Raw{Body: infoPayConfigMissing}
	}

	paycode := strings.Split(paytype, "$")[0]
	// createtype=0：先按 PHP 的顺序验证支付类文件与 site_payment 配置。
	// 支付 SDK 的 get_code 出参不迁移（Go 侧无 SDK 依赖，见 issue #375 / D-9）：
	// 该分支的终点——发起第三方支付——无法在 Go 侧完成，且白名单不开放批次6、
	// 本地 site_payment 恒空，故配置存在时提前返回空 raw，不写 pay_log，避免
	// 留下无法发起支付的孤儿记录。这是 L1-only 下有意的迁移边界。
	if createtype != 1 {
		if !paymentFileExists(paycode) {
			return nil, &ajax.Raw{Body: infoPayWayMissing2}
		}
		rows, ok := s.queryRows(ctx,
			"SELECT `pay_config` FROM `"+s.prefix+"site_payment` WHERE `pay_code` = ? AND `state` = 1", paycode)
		if !ok || len(rows) == 0 || !truthy(rows[0].str("pay_config")) {
			return nil, &ajax.Raw{Body: infoPayWayMissing}
		}
		return nil, &ajax.Raw{Body: ""}
	}
	bank := ""
	if i := strings.Index(paytype, "$"); i >= 0 {
		bank = paytype[i+1:]
	}
	if bank == "null" {
		bank = ""
	}

	order_sn := ordernum
	if strings.Contains(ordernum, ",") {
		order_sn = createOrdernum()
	}
	orderurl := s.orderDetailURL(ctx, host, ordernum)

	usePoint := 0
	if truthy(req.Params.Get("usePinput")) {
		usePoint = 1
	}
	if s.db != nil {
		var stored sqlNullInt
		_ = s.db.QueryRowContext(ctx,
			"SELECT `usePoint` FROM `"+s.prefix+"pay_log` WHERE `ordernum` = ?", order_sn).Scan(&stored)
		if stored.Valid {
			usePoint = int(stored.Int64)
		}
	}

	order := newOmap()
	order.set("service", "travel")
	order.set("order_amount", fmt.Sprintf("%.2f", price))
	order.set("order_sn", order_sn)
	order.set("subject", subject)
	order.set("bank", bank)
	order.set("ordernum", ordernum)
	order.set("orderurl", orderurl)

	// 清掉未付款历史记录 / 一小时前的未付款记录（两个 DELETE 都在组装之后）。
	s.execWrite(ctx, "DELETE FROM `"+s.prefix+"pay_log` WHERE `body` = ? AND `state` = 0", ordernum)
	s.execWrite(ctx, "DELETE FROM `"+s.prefix+"pay_log` WHERE `state` = 0 AND `pubdate` < ?", time.Now().Unix()-3600)

	paramData := phpSerializeValue(order)
	uid := s.viewerID(ctx, req)
	if uid == -1 {
		uid = phpInt64(req.Params.Get("userid"))
		if uid == -1 {
			uid = 0
		}
	}
	cityID := s.cityID(ctx, req, "")
	date := time.Now().Unix()
	ptCharge := 0.0 // 本地 site_payment 空 → countPayTypeCharge()=0

	var existed sqlNullInt
	found := false
	if s.db != nil {
		err := s.db.QueryRowContext(ctx,
			"SELECT `id` FROM `"+s.prefix+"pay_log` WHERE `ordernum` = ?", order_sn).Scan(&existed)
		found = err == nil
	}
	if !found {
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"pay_log` (`cityid`, `ordertype`, `ordernum`, `uid`, `body`, `amount`, `paytype`, `state`, `pubdate`, `param_data`, `pt_charge`, `usePoint`) VALUES (?, 'travel', ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)",
			cityID, order_sn, uid, ordernum, fmt.Sprintf("%.2f", price), paycode, date, paramData, ptCharge, usePoint)
	} else {
		s.execWrite(ctx,
			"UPDATE `"+s.prefix+"pay_log` SET `paytype` = ?, `amount` = ?, `param_data` = ?, `pt_charge` = ? WHERE `ordernum` = ?",
			paycode, fmt.Sprintf("%.2f", price), paramData, ptCharge, order_sn)
	}

	return order, nil
}

// paySuccessInternal 复刻 paySuccess()：$ordernums 逗号串，$paytype 支付类型串。
// updateMemberNotice / dataAsync 不迁移；memberLog 迁移（Dep.MemberLog）。
func (s *Service) paySuccessInternal(req *ajax.Request, ordernums, paytype string) {
	if ordernums == "" {
		return
	}
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	date := time.Now().Unix()
	for _, value := range strings.Split(ordernums, ",") {
		rows, ok := s.queryRows(ctx,
			"SELECT `id`, `userid`, `point`, `balance`, `payprice`, `paydate`, `proid`, `procount`, `orderprice`, `type`, `walktime`, `departuretime` FROM `"+
				s.prefix+"travel_order` WHERE `ordernum` = ?", value)
		if !ok || len(rows) == 0 {
			continue
		}
		r := rows[0]
		typ := r.str("type")
		proid := r.str("proid")
		orderid := r.str("id")
		walktime := r.str("walktime")
		procount := r.str("procount")
		upoint := r.str("point")
		ubalance := r.str("balance")
		payprice := r.str("payprice")
		paydate := r.str("paydate")
		departuretime := r.str("departuretime")
		userid := r.str("userid")

		title := ""
		uid := ""
		switch typ {
		case "1", "2":
			info, _ := s.queryRows(ctx,
				"SELECT `id`, `title`, `ticketid` FROM `"+s.prefix+"travel_ticketinfo` WHERE `id` = "+proid)
			if len(info) > 0 {
				title = info[0].str("title")
				var detail any
				if typ == "1" {
					detail = detailCall(req, info[0].str("ticketid"), s.ticketDetail)
				} else {
					detail = detailCall(req, info[0].str("ticketid"), s.agencyDetail)
				}
				uid = asString(fieldOf(detail, "company"))
				if uid == "" {
					uid = asString(fieldOf(fieldOf(detail, "store"), "userid"))
				}
			}
		case "3":
			info, _ := s.queryRows(ctx,
				"SELECT `id`, `title`, `hotelid` FROM `"+s.prefix+"travel_hotelroom` WHERE `id` = "+proid)
			if len(info) > 0 {
				title = info[0].str("title")
				detail := detailCall(req, info[0].str("hotelid"), s.hotelDetail)
				uid = asString(fieldOf(fieldOf(detail, "store"), "userid"))
			}
		case "4":
			detail := detailCall(req, proid, s.visaDetail)
			uid = asString(fieldOf(fieldOf(detail, "store"), "userid"))
			title = asString(fieldOf(detail, "title"))
		}

		if paydate != "0" && paydate != "" {
			continue
		}

		s.execWrite(ctx,
			"UPDATE `"+s.prefix+"travel_order` SET `orderstate` = 1, `paydate` = ?, `paytype` = ? WHERE `ordernum` = ?",
			date, paytype, value)
		switch typ {
		case "1", "2":
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_ticketinfo` SET `sale` = `sale` + "+procount+" WHERE `id` = ?", proid)
		case "3":
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_hotelroom` SET `valid` = 1, `sale` = `sale` + "+procount+" WHERE `id` = ?", proid)
		case "4":
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_visa` SET `sale` = `sale` + "+procount+" WHERE `id` = ?", proid)
		}

		totalPrice := phpFloatVal(payprice)
		if phpFloatVal(upoint) > 0 {
			s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `point` = `point` - ? WHERE `id` = ?", upoint, userid)
			balance := s.memberField(req, userid, "point")
			info := infoPayOrderLog + value
			s.execWrite(ctx,
				"INSERT INTO `"+s.prefix+"member_point` (`userid`, `type`, `amount`, `info`, `date`,`ctype`,`balance`) VALUES (?, '0', ?, ?, ?, 'xiaofei', ?)",
				userid, upoint, info, date, balance)
		}
		if phpFloatVal(ubalance) > 0 {
			s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` - ? WHERE `id` = ?", ubalance, userid)
			totalPrice = phpFloatVal(ubalance)
		}
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `freeze` = `freeze` + ? WHERE `id` = ?", totalPrice, userid)

		urlParam := phpSerializeValue(newOmapFrom(
			"service", "member", "type", "user", "template", "orderdetail", "action", "travel", "id", orderid))
		if phpFloatVal(ubalance) > 0 {
			pid := s.payLogID(ctx, value)
			usermoney := s.memberField(req, userid, "money")
			info := infoPayOrderLog + value
			s.execWrite(ctx,
				"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`pid`,`urlParam`,`title`,`ordernum`,`balance`) VALUES (?, '0', ?, ?, ?, 'travel', 'xiaofei', ?, ?, ?, ?, ?)",
				userid, totalPrice, info, date, pid, urlParam, infoTravelSpend+typeNameOf(typ), value, usermoney)
		}

		expireddate := walktime
		if typ == "3" {
			expireddate = departuretime
		}
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"travelquan` (`orderid`, `cardnum`, `carddate`, `usedate`, `expireddate`) VALUES (?, ?, ?, 0, ?)",
			orderid, genCardNum(), date, expireddate)
		s.operLog(req.HTTP, phpInt64(userid), "travel", "order", 0, "insert",
			"下单("+value+"=>"+phpFloatString(totalPrice)+"元)", "", "")
		_ = title
		_ = uid
	}
}

// newOmapFrom 按给定顺序生成有序 assoc（用于 serialize($param)）。
func newOmapFrom(kv ...string) *omap {
	m := newOmap()
	for i := 0; i+1 < len(kv); i += 2 {
		m.set(kv[i], kv[i+1])
	}
	return m
}

// payLogID 取 pay_log.id（SELECT id FROM pay_log WHERE body=? AND state=1）。
func (s *Service) payLogID(ctx context.Context, body string) string {
	if s.db == nil {
		return ""
	}
	var v sql.NullString
	_ = s.db.QueryRowContext(ctx,
		"SELECT `id` FROM `"+s.prefix+"pay_log` WHERE `body` = ? AND `state` = 1", body).Scan(&v)
	if v.Valid {
		return v.String
	}
	return ""
}

func typeNameOf(typ string) string {
	switch typ {
	case "1":
		return "景点门票"
	case "2":
		return "周边游"
	case "3":
		return "酒店入驻"
	case "4":
		return "签证"
	}
	return ""
}

// deal 下单（travel.class.php:6295-6632，写路径只做 L1）。
func (s *Service) deal(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	userid := s.viewerID(ctx, req)
	m, _ := s.memberInfoOfViewer(req)
	if infoInt(m, "is_staff") == 1 {
		return respFail(infoStaffNoOrder)
	}
	if userid == -1 {
		return respFail(infoLoginTimeout)
	}

	typ := phpInt(req.Params.Get("type"))
	proid := phpInt(req.Params.Get("proid"))
	procount := phpInt(req.Params.Get("procount"))
	// PHP GetMkTime 对纯数字串原样返回（时间戳），getMkTimeCalc 会误当日期解析。
	// 用数字感知的 phpGetMkTime，与 specialtime 的 stime/etime（order.go）同口径。
	walktime := phpGetMkTime(req.Params.Get("walktime"))
	departuretime := phpGetMkTime(req.Params.Get("departuretime"))
	usePinput := phpInt(req.ParamsEscaped.Get("usePinput"))
	userpoint := phpFloatVal(s.memberField(req, "", "point"))
	note := operFiltered(req.ParamsEscaped.Get("note"))

	if proid == 0 {
		return respFail(infoAddrFormat)
	}
	if procount == 0 {
		return respFail(infoCountEmpty)
	}

	backpeople, backcontact, backaddress := "", "", ""
	if typ == 4 {
		addrid := req.Params.Get("addressid")
		if !truthy(addrid) {
			return respFail(infoBackAddrEmpty)
		}
		rows, ok := s.queryRows(ctx,
			"SELECT * FROM `"+s.prefix+"member_address` WHERE `uid` = ? AND `id` = "+addrid, userid)
		if !ok || len(rows) == 0 {
			return respFail(infoAddrMissing)
		}
		r := rows[0]
		chain := s.areaChain(ctx, int(phpInt64(r.str("addrid"))))
		names := areaNames(chain)
		parts := make([]string, 0, len(names))
		for _, n := range names {
			parts = append(parts, asString(n))
		}
		backaddress = strings.Join(parts, " ") + r.str("address")
		backpeople = r.str("person")
		mobile, tel := r.str("mobile"), r.str("tel")
		backcontact = tel
		if truthy(mobile) {
			backcontact = mobile
			if truthy(tel) {
				backcontact += " / " + tel
			}
		}
	}

	store := ""
	price := 0.0
	orderprice := any("") // PHP 未赋值变量在 SQL 单引号字面量里插成空串（非 NULL）
	pricepoint := 0.0

	switch typ {
	case 1, 2:
		rows, ok := s.queryRows(ctx,
			"SELECT `id`, `title`, `ticketid`, `price`, `specialtime` FROM `"+s.prefix+"travel_ticketinfo` WHERE `id` = "+strconv.Itoa(proid))
		if !ok || len(rows) == 0 {
			return respFail(infoTicketMissing)
		}
		ticket := rows[0]
		var detail any
		if typ == 1 {
			detail = detailCall(req, ticket.str("ticketid"), s.ticketDetail)
		} else {
			detail = detailCall(req, ticket.str("ticketid"), s.agencyDetail)
		}
		store = asString(fieldOf(fieldOf(detail, "store"), "id"))
		if looseStrEqual(asString(fieldOf(fieldOf(detail, "store"), "userid")), strconv.FormatInt(userid, 10)) {
			return respFail(infoBuyOwnTicket)
		}
		price = phpFloatVal(ticket.str("price")) * float64(procount)
		specials, _ := phpUnserAny(ticket.str("specialtime"))
		var prices []float64
		for _, item := range phpForeachItems(specials) {
			m, isMap := valMapOf(item.val)
			if !isMap {
				continue
			}
			if walktime >= phpGetMkTime(asString(m["stime"])) && walktime < phpGetMkTime(asString(m["etime"])) {
				prices = append(prices, phpFloatVal(asString(m["price"])))
			}
		}
		if len(prices) > 0 {
			pri := prices[len(prices)-1]
			if usePinput == 1 {
				pointPrice := getJifenTravel(pri)
				pricepoint = pointPrice * pointRatio
				if pricepoint > userpoint {
					pricepoint = userpoint
					pointPrice = pricepoint / pointRatio
				}
				orderprice = price
				price, _ = strconv.ParseFloat(fmt.Sprintf("%.2f", pri-pointPrice), 64)
			} else {
				price = prices[len(prices)-1]
			}
		} else {
			orderprice = price
			if usePinput == 1 {
				pointPrice := getJifenTravel(price)
				pricepoint = pointPrice * pointRatio
				if pricepoint > userpoint {
					pricepoint = userpoint
					pointPrice = pricepoint / pointRatio
				}
				price, _ = strconv.ParseFloat(fmt.Sprintf("%.2f", price-pointPrice), 64)
			}
		}
	case 3:
		rows, ok := s.queryRows(ctx,
			"SELECT `id`, `title`, `hotelid`, `price`, `specialtime` FROM `"+s.prefix+"travel_hotelroom` WHERE `id` = "+strconv.Itoa(proid))
		if !ok || len(rows) == 0 {
			return respFail(infoRoomMissing)
		}
		room := rows[0]
		detail := detailCall(req, room.str("hotelid"), s.hotelDetail)
		store = asString(fieldOf(fieldOf(detail, "store"), "id"))
		if looseStrEqual(asString(fieldOf(fieldOf(detail, "store"), "userid")), strconv.FormatInt(userid, 10)) {
			return respFail(infoBuyOwnTicket)
		}
		yprice := phpFloatVal(room.str("price"))
		specials, _ := phpUnserAny(room.str("specialtime"))
		times := make([]int64, 0)
		for start := departuretime - 86400; start >= walktime; start -= 86400 {
			times = append(times, start)
		}
		tsprice := 0.0
		items := phpForeachItems(specials)
		if len(items) > 0 {
			for _, item := range items {
				m, isMap := valMapOf(item.val)
				if !isMap {
					continue
				}
				// 与 ticket 分支 / order.go 同口径：specialtime 的 stime/etime 走
				// 数字感知的 phpGetMkTime（纯数字时间戳不可当日期解析）。
				st, et := phpGetMkTime(asString(m["stime"])), phpGetMkTime(asString(m["etime"]))
				sp := phpFloatVal(asString(m["price"]))
				for _, v := range times {
					if v >= st && v < et {
						tsprice += sp
					} else {
						tsprice += yprice
					}
				}
			}
			tsprice /= float64(len(items))
		} else {
			days := float64(len(times))
			tsprice = float64(procount) * days * yprice
		}
		price = tsprice
		orderprice = price
		if usePinput == 1 {
			pointPrice := getJifenTravel(tsprice)
			pricepoint = pointPrice * pointRatio
			if pricepoint > userpoint {
				pricepoint = userpoint
				pointPrice = pricepoint / pointRatio
			}
			price, _ = strconv.ParseFloat(fmt.Sprintf("%.2f", tsprice-pointPrice), 64)
		}
	case 4:
		detail := detailCall(req, strconv.Itoa(proid), s.visaDetail)
		store = asString(fieldOf(fieldOf(detail, "store"), "id"))
		if looseStrEqual(asString(fieldOf(fieldOf(detail, "store"), "userid")), strconv.FormatInt(userid, 10)) {
			return respFail(infoVisaOwn)
		}
		price = phpFloatVal(asString(fieldOf(detail, "price"))) * float64(procount)
		orderprice = price
		if usePinput == 1 {
			pointPrice := getJifenTravel(price)
			pricepoint = pointPrice * pointRatio
			if pricepoint > userpoint {
				pricepoint = userpoint
				pointPrice = pricepoint / pointRatio
			}
			price, _ = strconv.ParseFloat(fmt.Sprintf("%.2f", price-pointPrice), 64)
		}
	default:
		// PHP deal 的 if/elseif(1..4) 无 else：未知 type 不拦，store/price/
		// orderprice 保持初始值（""、0），继续走 INSERT；失败返回「下单失败」。
		// 不能用 default 门禁返回 101，那会偏离 PHP。
	}

	ordernum := createOrdernum()
	pubdate := time.Now().Unix()
	nopaydate := pubdate + 1800
	ok := s.execWrite(ctx,
		"INSERT INTO `"+s.prefix+"travel_order` (`ordernum`, `store`, `proid`, `userid`, `orderstate`, `orderdate`, `procount`, `people`, `contact`, `orderprice`, `payprice`, `type`, `tab`, `idcard`, `walktime`, `nopaydate`, `departuretime`, `applicantinformation`, `email`, `note`, `backpeople`, `backcontact`, `backaddress`, `point`) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, 'travel', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		ordernum, store, proid, userid, pubdate, procount,
		req.ParamsEscaped.Get("people"), req.ParamsEscaped.Get("contact"), orderprice, phpFloatString(price), typ,
		req.ParamsEscaped.Get("idcard"), walktime, nopaydate, departuretime,
		req.ParamsEscaped.Get("applicantinformation"), req.ParamsEscaped.Get("email"), note,
		backpeople, backcontact, backaddress, phpFloatString(pricepoint))
	if !ok {
		return respFail(infoSaveFail)
	}

	if price == 0 {
		var paytypes []string
		lastUserID := userid
		lastTyp := typ
		for _, value := range strings.Split(ordernum, ",") {
			rows, _ := s.queryRows(ctx,
				"SELECT `id`, `userid`, `point`, `balance`, `type` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", value)
			if len(rows) == 0 {
				continue
			}
			r := rows[0]
			lastUserID = phpInt64(r.str("userid"))
			lastTyp = phpInt(r.str("type"))
			if phpFloatVal(r.str("point")) > 0 {
				paytypes = append(paytypes, "point")
			}
			if phpFloatVal(r.str("balance")) > 0 {
				paytypes = append(paytypes, "money")
			}
		}
		paylognum := createOrdernum()
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"pay_log` (`ordertype`, `ordernum`, `uid`, `body`, `amount`, `paytype`, `state`) VALUES ('travel', ?, ?, ?, 0, ?, 1)",
			paylognum, lastUserID, ordernum, strings.Join(paytypes, ","))
		s.paySuccessInternal(req, ordernum, strings.Join(paytypes, ","))
		return s.successURL(req, paylognum, lastTyp)
	}

	order, raw := s.createPayForm(req, ordernum, price, "", infoOrderSubject, 1)
	if raw != nil {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: raw}
	}
	m2 := newOmap()
	if o, ok := order.(*omap); ok {
		m2 = o
	}
	m2.set("timeout", time.Now().Unix()+1800)
	return ajax.Response{State: ajax.StateOK, Info: m2}
}

// successURL 复刻 deal/pay 的支付成功跳转：PC success，移动端各类型模板。
func (s *Service) successURL(req *ajax.Request, ordernum string, typ int) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	host := reqHost(req)
	var tmpl string
	if !isMobile(req.HTTP) {
		tmpl = "success"
	} else {
		switch typ {
		case 1, 2:
			tmpl = "travel-ticketstate"
		case 3:
			tmpl = "travel-hotelstate"
		default:
			tmpl = "payreturn"
		}
	}
	var u string
	if isMobile(req.HTTP) && typ == 4 {
		// PHP 的 payreturn 分支把 ordernum 放在命名参数而非 param= 里。
		u = s.urlOfRaw(ctx, host, "service", "travel", "template", tmpl, "ordernum", ordernum)
	} else if isMobile(req.HTTP) {
		u = s.urlOfRaw(ctx, host, "service", "travel", "template", tmpl, "param", "ordernum="+ordernum)
	} else {
		u = s.urlOfRaw(ctx, host, "service", "travel", "template", tmpl,
			"param", "ordernum="+ordernum+"&type="+strconv.Itoa(typ))
	}
	return ajax.Response{State: ajax.StateOK, Info: u}
}

func isMobile(r *http.Request) bool {
	if r == nil {
		return false
	}
	ua := strings.ToLower(r.UserAgent())
	for _, k := range []string{"mobile", "android", "iphone", "ipod", "windows phone"} {
		if strings.Contains(ua, k) {
			return true
		}
	}
	return false
}

// pay 支付（travel.class.php:6801-7056，写路径只做 L1）。
func (s *Service) pay(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	m, _ := s.memberInfoOfViewer(req)
	if infoInt(m, "is_staff") == 1 {
		return respFail(infoStaffNoOrder)
	}
	orig := req.Params
	total := s.checkPayAmount(req)
	sub := *req
	sub.Params = orig
	sub.ParamsEscaped = orig
	pc := s.payCheckImpl(&sub)
	pcOK, _ := pc.(string)
	if pcOK != dsqlUpdateOK || total.State != ajax.StateOK {
		loc := s.urlOfRaw(ctx, reqHost(req), "service", "member", "type", "user",
			"template", "order", "module", "travel")
		return ajax.Response{State: stateParamFailed, Info: "",
			Raw: &ajax.Raw{Body: "", Status: http.StatusFound, Location: loc}}
	}
	amountText := asString(total.Info)
	payTotalAmount := phpFloatVal(amountText)

	ordernum := orig.Get("ordernum")
	paytype := orig.Get("paytype")
	orderfinal := phpInt(orig.Get("orderfinal"))
	useBalance := truthy(orig.Get("useBalance"))
	balance := phpFloatVal(orig.Get("balance"))
	ordernums := strings.Split(ordernum, ",")

	if orderfinal == 1 {
		order, raw := s.createPayForm(req, ordernum, payTotalAmount, "", infoOrderSubject, 1)
		if raw != nil {
			return ajax.Response{State: stateParamFailed, Info: "", Raw: raw}
		}
		if o, ok := order.(*omap); ok {
			o.set("timeout", time.Now().Unix()+1800)
			return ajax.Response{State: ajax.StateOK, Info: o}
		}
		return respNoData()
	}

	// $point 恒空（源码注释掉）→ 只有 balance 分支可达。
	// PHP 用 !empty($balance)（travel.class.php:6865）：负数余额也算真，
	// 与同文件 sweepcode 分支的 balance != 0 同口径，不能用 > 0。
	if useBalance && balance != 0 {
		balanceMoney := balance
		for _, value := range ordernums {
			rows, ok := s.queryRows(ctx,
				"SELECT `payprice` AS `orderprice` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", value)
			if !ok || len(rows) == 0 {
				continue
			}
			oprice := phpFloatVal(rows[0].str("orderprice"))
			useBalanceMoney := 0.0
			if oprice < balanceMoney {
				balanceMoney -= oprice
				useBalanceMoney = oprice
			} else {
				oprice -= balanceMoney
				useBalanceMoney = balanceMoney
				balanceMoney = 0
			}
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `balance` = ? WHERE `ordernum` = ?",
				phpFloatString(useBalanceMoney), value)
		}
	} else {
		for _, value := range ordernums {
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `balance` = 0 WHERE `ordernum` = ?", value)
		}
	}

	if payTotalAmount <= 0 {
		var paytypes []string
		lastUserID := int64(0)
		lastTyp := 0
		for _, value := range ordernums {
			rows, _ := s.queryRows(ctx,
				"SELECT `id`, `userid`, `point`, `balance`, `type` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", value)
			if len(rows) == 0 {
				continue
			}
			r := rows[0]
			lastUserID = phpInt64(r.str("userid"))
			lastTyp = phpInt(r.str("type"))
			if phpFloatVal(r.str("point")) > 0 {
				paytypes = append(paytypes, "point")
			}
			if phpFloatVal(r.str("balance")) > 0 {
				paytypes = append(paytypes, "money")
			}
		}
		joined := strings.Join(paytypes, ",")
		found := s.countRows(ctx, "SELECT `id` FROM `"+s.prefix+"pay_log` WHERE `ordernum` = ?", ordernum) > 0
		if found && lastUserID > 0 {
			s.execWrite(ctx,
				"UPDATE `"+s.prefix+"pay_log` SET `ordertype` = 'travel', `ordernum` = ?, `uid` = ?, `body` = ?, `amount` = 0, `paytype` = ?, `state` = 1 WHERE `ordernum` = ? AND `ordertype` = 'travel'",
				ordernum, lastUserID, ordernum, joined, ordernum)
		} else if lastUserID > 0 {
			s.execWrite(ctx,
				"INSERT INTO `"+s.prefix+"pay_log` (`ordertype`, `ordernum`, `uid`, `body`, `amount`, `paytype`, `state`, `pubdate`) VALUES ('travel', ?, ?, ?, 0, ?, 1, ?)",
				ordernum, lastUserID, ordernum, joined, time.Now().Unix())
		}
		s.paySuccessInternal(req, ordernum, joined)
		return s.successURLRaw(req, ordernum, lastTyp)
	}

	if paytype == "" {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: &ajax.Raw{Body: infoPayConfigMissing}}
	}
	order, raw := s.createPayForm(req, ordernum, payTotalAmount, paytype, infoOrderSubject, 0)
	if raw != nil {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: raw}
	}
	return ajax.Response{State: ajax.StateOK, Info: order}
}

// successURLRaw 与 successURL 相同，但 pay() 在支付成功分支的 param 用原 ordernum。
func (s *Service) successURLRaw(req *ajax.Request, ordernum string, typ int) ajax.Response {
	return s.successURL(req, ordernum, typ)
}

// sweepcode 扫码支付（travel.class.php:7060-7203，写路径只做 L1）。
func (s *Service) sweepcode(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	orig := req.Params
	total := s.checkPayAmount(req)
	if total.State != ajax.StateOK {
		// PHP: `else return $payTotalAmount;` —— 原样把错误数组交外层包装。
		return total
	}
	sub := *req
	sub.Params = orig
	sub.ParamsEscaped = orig
	_ = s.payCheckImpl(&sub)
	amount := phpFloatVal(asString(total.Info))

	ordernum := orig.Get("ordernum")
	paytype := orig.Get("paytype")
	final := phpInt(orig.Get("final"))
	usePinput := truthy(orig.Get("usePinput"))
	useBalance := truthy(orig.Get("useBalance"))
	balance := phpFloatVal(orig.Get("balance"))
	ordernums := strings.Split(ordernum, ",")

	totalPrice := 0.0
	for _, value := range ordernums {
		rows, ok := s.queryRows(ctx,
			"SELECT `procount`, `orderprice` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", value)
		if ok && len(rows) > 0 {
			totalPrice += phpFloatVal(rows[0].str("orderprice")) * phpFloatVal(rows[0].str("procount"))
		}
	}
	point := getJifenTravel(totalPrice)
	if (final == 1 && usePinput && point != 0) || (useBalance && balance != 0) { // PHP 运算符优先级照抄
		pointMoney := 0.0
		if usePinput {
			pointMoney = point / pointRatio
		}
		balanceMoney := balance
		for _, value := range ordernums {
			rows, ok := s.queryRows(ctx,
				"SELECT `procount`, `orderprice` FROM `"+s.prefix+"travel_order` WHERE `ordernum` = ?", value)
			if !ok || len(rows) == 0 {
				continue
			}
			oprice := phpFloatVal(rows[0].str("orderprice")) * phpFloatVal(rows[0].str("procount"))
			if oprice < pointMoney {
				pointMoney -= oprice
				oprice = 0
			} else {
				oprice -= pointMoney
				pointMoney = 0
				if oprice < balanceMoney {
					balanceMoney -= oprice
					oprice = 0
				} else {
					oprice -= balanceMoney
					balanceMoney = 0
				}
			}
			s.execWrite(ctx, "UPDATE `"+s.prefix+"pay_log` SET `amount` = ? WHERE `body` = ?",
				phpFloatString(oprice), value)
		}
	}

	if s.viewerID(ctx, req) == -1 {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: &ajax.Raw{Body: infoLoginTimeout}}
	}
	if amount <= 0 {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: &ajax.Raw{Body: infoPayAmountBad}}
	}
	if !truthy(paytype) {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: &ajax.Raw{Body: infoPayWayChoose}}
	}
	if ordernum == "" {
		ordernum = createOrdernum()
	}
	if isMobile(req.HTTP) && final == 0 {
		q := url.Values{}
		for k, vs := range orig {
			q[k] = vs
		}
		q.Set("ordernum", ordernum)
		q.Set("ordertype", "deposit")
		loc := s.urlOfRaw(ctx, reqHost(req), "service", "member", "type", "user",
			"template", "pay", "param", q.Encode())
		return ajax.Response{State: stateParamFailed, Info: "",
			Raw: &ajax.Raw{Body: "", Status: http.StatusFound, Location: loc}}
	}
	order, raw := s.createPayForm(req, ordernum, amount, paytype, infoScanSubject, 0)
	if raw != nil {
		return ajax.Response{State: stateParamFailed, Info: "", Raw: raw}
	}
	return ajax.Response{State: ajax.StateOK, Info: order}
}

// 供后续 refund.go 复用的常量（travel[13][13] / [71]）。
const (
	infoTicketMissing = "门票信息不存在"
	infoRoomMissing   = "房间信息不存在"
)
