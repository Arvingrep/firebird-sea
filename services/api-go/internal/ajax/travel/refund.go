// refund.go 是 travel 批次6（#375）的 operOrder / refund / refundPay /
// refuseRefund / useQuan / cancelQuan / receipt。
//
// 全部为写路径，按 #355 只做 L1。updateMemberNotice / updateAdminNotice /
// dataAsync / rfbpShareAllocation / getWxpaySubMchid 不迁移（已知偏差）。
package travel

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/arvingrep/firebird-sea/services/api-go/internal/ajax"
)

const (
	infoRefundFail      = "操作失败，请核实订单状态后再操作！"
	infoRefundApplyOK   = "操作成功！"
	infoStaffRefundFail = "商家权限验证失败！"
	infoBonusRefundOK   = "退款成功！"
	infoQuanConsumeOK   = "消费成功！"
	infoQuanConsumeFail = "消费失败，请检查您输入的旅游券密码！"
	infoQuanCancelOK    = "操作成功！"
	infoReceiptOK       = "操作成功"
	infoOverdueCancel   = "逾期不可取消"
	infoReverseCancelOK = "提交成功！"
	infoSaveDBError     = "保存到数据时发生错误，请检查字段内容！"
)

// refundFreeze 减去买家冻结金额并复刻「<0 重置为 0」的补丁 UPDATE。
func (s *Service) refundFreeze(ctx context.Context, userid, amount string) {
	if !s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `freeze` = `freeze` - ? WHERE `id` = ?", amount, userid) {
		return
	}
	if s.db == nil {
		return
	}
	var v sql.NullString
	_ = s.db.QueryRowContext(ctx, "SELECT `freeze` FROM `"+s.prefix+"member` WHERE `id` = ?", userid).Scan(&v)
	if v.Valid && phpFloatVal(v.String) < 0 {
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `freeze` = 0 WHERE `id` = ?", userid)
	}
}

// cityCommissionTravel 复刻 cityCommission($cityid,'travel')：
// site_city.config 反序列化后取 siteConfig.cfg_fztravelFee，空则回落全局 15。
func (s *Service) cityCommissionTravel(ctx context.Context, cityid int) float64 {
	if s.db == nil {
		return 15
	}
	var raw sql.NullString
	_ = s.db.QueryRowContext(ctx,
		"SELECT `config` FROM `"+s.prefix+"site_city` WHERE `cid` = ?", cityid).Scan(&raw)
	if !raw.Valid || raw.String == "" {
		return 15
	}
	data, ok := phpUnserAny(raw.String)
	if !ok {
		return 15
	}
	m, ok := valMapOf(data)
	if !ok {
		return 15
	}
	sec, ok := valMapOf(m["siteConfig"])
	if !ok || !truthyAny(sec["cfg_fztravelFee"]) {
		return 15
	}
	return phpFloatVal(asString(sec["cfg_fztravelFee"]))
}

// substationAmount 复刻 substationAmount($lastid,$cityid)。
func (s *Service) substationAmount(ctx context.Context, lastid int64, cityid int) {
	if cityid == 0 || s.db == nil || lastid <= 0 {
		return
	}
	var v sql.NullString
	_ = s.db.QueryRowContext(ctx,
		"SELECT `money` FROM `"+s.prefix+"site_city` WHERE `cid` = ?", cityid).Scan(&v)
	if !v.Valid {
		return
	}
	s.execWrite(ctx,
		"UPDATE `"+s.prefix+"member_money` SET `substation` = ? WHERE `id` = ? AND `cityid` = ?",
		v.String, lastid, cityid)
}

// lastInsertID 取 dsqlOper(...,"lastid") 的返回值。
func (s *Service) lastInsertID(res sql.Result) int64 {
	if res == nil {
		return 0
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0
	}
	return id
}

// insertMemberPoint 复刻 member_point 流水（type=1 退回 / 0 消费）。
func (s *Service) insertMemberPoint(ctx context.Context, userid, typ, amount, info, date, ctype, balance string) {
	s.execWrite(ctx,
		"INSERT INTO `"+s.prefix+"member_point` (`userid`, `type`, `amount`, `info`, `date`,`ctype`,`balance`) VALUES (?, ?, ?, ?, ?, ?, ?)",
		userid, typ, amount, info, date, ctype, balance)
}

// returnPointTravel 复刻 (new member())->returnPoint('travel',...) 的用户分支。
// cfg_returnPointState=1、cfg_returnPoint_travel=3；商家入账分支因
// $cfg_ruzhangPointFee_travel 未定义（null → 0）不可达。
func (s *Service) returnPointTravel(req *ajax.Request, userid, amount, bAmount, ordernum string, buid int64) {
	_ = bAmount
	_ = buid
	if phpInt64(userid) == 0 {
		return
	}
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	point := int64(phpFloatVal(amount) * 3 / 100)
	if point <= 0 {
		return
	}
	if !s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `point` = `point` + ? WHERE `id` = ?", point, userid) {
		return
	}
	balance := s.memberField(req, userid, "point")
	if !truthy(balance) {
		return
	}
	s.insertMemberPoint(ctx, userid, "1", strconv.FormatInt(point, 10),
		"旅游订单返积分："+ordernum, strconv.FormatInt(time.Now().Unix(), 10), "zengsong", balance)
}

// operOrder 操作订单状态（travel.class.php:8077-8223，写）。
func (s *Service) operOrder(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	userid := s.viewerID(ctx, req)
	if userid == -1 {
		return respFail(infoLoginTimeout)
	}
	id := req.Params.Get("id")
	if !truthy(id) {
		return respFail(infoAddrFormat)
	}
	oper := req.Params.Get("oper")
	date := time.Now().Unix()

	if oper == "cancelrefund" {
		rows, ok := s.queryRows(ctx,
			"SELECT `id`, `userid`, `refundtorderstate` FROM `"+s.prefix+"travel_order` WHERE `id` = "+numericSQL(id))
		if !ok || len(rows) == 0 {
			return ajax.Response{State: stateParamFailed, Info: infoOrderGone}
		}
		state := rows[0].str("refundtorderstate")
		if !s.execWrite(ctx,
			"UPDATE `"+s.prefix+"travel_order` SET `ret-date` = 0, `refundtorderstate` = 0, `orderstate` = ?, `ret-state` = 0 WHERE `id` = "+numericSQL(id),
			state) {
			return respFail(infoSaveDBError)
		}
		return respOK(infoReverseCancelOK)
	}

	if oper != "cancel" {
		return respNoData()
	}
	rows, ok := s.queryRows(ctx,
		"SELECT `id`, `proid`, `type`, `procount`, `userid`, `ordernum`, `walktime`, `point`, `balance`, `payprice` FROM `"+
			s.prefix+"travel_order` WHERE `id` = "+numericSQL(id))
	if !ok || len(rows) == 0 {
		return ajax.Response{State: stateParamFailed, Info: infoOrderGone}
	}
	r := rows[0]
	point, balance, payprice := r.str("point"), r.str("balance"), r.str("payprice")
	ordernum, typ, procount, proid, walktime := r.str("ordernum"), r.str("type"), r.str("procount"), r.str("proid"), r.str("walktime")

	// PHP travel.class.php:8129 用站点时区（Etc/GMT-8 = UTC+8）的当天零点。
	// time.Now().Year()/Month()/Day() 取宿主本地日历，UTC 主机凌晨会早一天，
	// 错误地允许取消昨天订单；todayStart() 固定用 gmt8 取日期。
	now1 := todayStart()
	if typ == "3" {
		if phpInt64(walktime) < now1 {
			return ajax.Response{State: stateParamFailed, Info: infoOverdueCancel}
		}
		s.execWrite(ctx,
			"UPDATE `"+s.prefix+"travel_hotelroom` SET `sale` = `sale` - "+numericSQL(procount)+" WHERE `id` = ?", proid)
	}
	s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `orderstate` = 7 WHERE `id` = "+numericSQL(id))

	if truthy(point) {
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `point` = `point` + ? WHERE `id` = ?", point, userid)
		userpoint := s.memberField(req, strconv.FormatInt(userid, 10), "point")
		s.insertMemberPoint(ctx, strconv.FormatInt(userid, 10), "1", point,
			infoOrderPointRefund+ordernum, strconv.FormatInt(date, 10), "tuihui", userpoint)
	}

	urlParam := phpSerializeValue(newOmapFrom(
		"service", "member", "type", "user", "template", "orderdetail", "action", "travel", "id", id))
	// $money 在构造 $tuikuan 时未赋值 → money_amount=null；布尔/零是 int，
	// $point 来自 DB 是字符串。
	// PHP travel.class.php:8179 恒序列化 paytype='余额'（与 point 无关）；
	// key 名 PHP 亦为 truemoneysy（同样拼写），逐字节对齐。
	tuikuanMap := newOmap()
	tuikuanMap.set("paytype", "余额")
	tuikuanMap.set("truemoneysy", 0)
	tuikuanMap.set("money_amount", nil)
	tuikuanMap.set("point", point)
	tuikuanMap.set("refrunddate", 0)
	tuikuanMap.set("refrundno", 0)
	tuikuan := phpSerializeValue(tuikuanMap)

	money := phpFloatVal(balance) + phpFloatVal(payprice)
	if money > 0 {
		ms := phpFloatString(money)
		uid := strconv.FormatInt(userid, 10)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` + ? WHERE `id` = ?", ms, uid)
		usermoney := s.memberField(req, uid, "money")
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`urlParam`,`ordernum`,`tuikuanparam`,`title`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', 'tuikuan', ?, ?, ?, '旅游消费', ?)",
			uid, ms, infoOrderPointRefund+ordernum, date, urlParam, ordernum, tuikuan, usermoney)
		s.refundFreeze(ctx, uid, ms)
	}
	return respOK(infoReverseCancelOK)
}

// refund 买家申请退款（travel.class.php:8228-8318，写）。
func (s *Service) refund(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	id := req.Params.Get("id")
	if !truthy(id) {
		return respFail(infoAddrFormat)
	}
	uid := s.viewerID(ctx, req)
	if uid == -1 {
		return respFail(infoLoginTimeout)
	}
	rows, ok := s.queryRows(ctx,
		"SELECT o.`id`, o.`ordernum`, o.`orderstate`, s.`userid` AS uid FROM `"+s.prefix+"travel_order` o LEFT JOIN `"+
			s.prefix+"travel_store` s ON o.`store` = s.`id` WHERE o.`id` = ? AND o.`userid` = ? AND (o.`orderstate` = 1 OR o.`orderstate` = 5 OR o.`orderstate` = 2 OR o.`orderstate` = 4 OR o.`orderstate` = 10) AND o.`ret-state` = 0",
		id, uid)
	if !ok || len(rows) == 0 {
		return respFail(infoRefundFail)
	}
	state := rows[0].str("orderstate")
	kefu := phpInt(req.Params.Get("kefu"))
	nextState := "8"
	if kefu == 1 {
		nextState = "10"
	}
	s.execWrite(ctx,
		"UPDATE `"+s.prefix+"travel_order` SET `refundtorderstate` = ?, `orderstate` = ?, `ret-state` = 1, `ret-date` = ?, `ret-type` = ?, `ret-note` = ?, `kefu` = ? WHERE `id` = ?",
		state, nextState, time.Now().Unix(), req.ParamsEscaped.Get("type"),
		operRaw(req.ParamsEscaped.Get("content")), kefu, id)
	return respOK(infoRefundApplyOK)
}

// refundPay 商家退款（travel.class.php:8323-8518，写）。
func (s *Service) refundPay(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	id := req.Params.Get("id")
	if !truthy(id) {
		return respFail(infoAddrFormat)
	}
	uid := s.viewerID(ctx, req)
	m, _ := s.memberInfoOfViewer(req)
	if infoInt(m, "is_staff") == 1 {
		if !verificationStaffTravel(m, "3") {
			return respFail(infoStaffRefundFail)
		}
		uid = int64(infoInt(m, "companyuid"))
	}
	if uid == -1 {
		return respFail(infoLoginTimeout)
	}
	rows, ok := s.queryRows(ctx,
		"SELECT o.`id`, o.`ordernum`, o.`point`, o.`proid`, o.`type`, o.`balance`, o.`payprice`, o.`paytype`, o.`procount`, o.`userid` FROM `"+
			s.prefix+"travel_order` o LEFT JOIN `"+s.prefix+"travel_store` s ON o.`store` = s.`id` WHERE o.`id` = ? AND s.`userid` = ? AND o.`orderstate` = 8 AND o.`ret-state` = 1",
		id, uid)
	if !ok || len(rows) == 0 {
		return respFail(infoRefundFail)
	}
	r := rows[0]
	date := time.Now().Unix()
	proid, typ, procount := r.str("proid"), r.str("type"), r.str("procount")
	switch typ {
	case "1", "2":
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_ticketinfo` SET `sale` = `sale` - "+numericSQL(procount)+" WHERE `id` = ?", proid)
	case "3":
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_hotelroom` SET `valid` = 0, `sale` = `sale` - "+numericSQL(procount)+" WHERE `id` = ?", proid)
	case "4":
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_visa` SET `sale` = `sale` - "+numericSQL(procount)+" WHERE `id` = ?", proid)
	}
	s.execWrite(ctx,
		"UPDATE `"+s.prefix+"travel_order` SET `ret-state` = 0, `orderstate` = 9, `ret-ok-date` = ? WHERE `id` = ?",
		date, id)

	userid, point, paytype := r.str("userid"), r.str("point"), r.str("paytype")
	if phpFloatVal(point) > 0 {
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `point` = `point` + ? WHERE `id` = ?", point, userid)
		balance := s.memberField(req, userid, "point")
		s.insertMemberPoint(ctx, userid, "1", point, infoOrderPointRefund+r.str("ordernum"),
			strconv.FormatInt(date, 10), "tuihui", balance)
	}
	money := phpFloatVal(r.str("balance")) + phpFloatVal(r.str("payprice"))
	uidStr := userid
	if money > 0 && paytype != "huoniao_bonus" {
		ms := phpFloatString(money)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` + ? WHERE `id` = ?", ms, uidStr)
		balance := s.memberField(req, uidStr, "money")
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', 'tuikuan', ?)",
			uidStr, ms, infoOrderPointRefund+r.str("ordernum"), date, balance)
		s.refundFreeze(ctx, uidStr, ms)
	}
	if paytype == "huoniao_bonus" {
		ms := phpFloatString(money)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `bonus` = `bonus` + ? WHERE `id` = ?", ms, uidStr)
		bonus := s.memberField(req, uidStr, "bonus")
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_bonus` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', ?)",
			uidStr, r.str("payprice"), fmt.Sprintf("旅游订单退回(消费金退款:%s)：%s", r.str("payprice"), r.str("ordernum")), date, bonus)
	}
	return respOK(infoBonusRefundOK)
}

// refuseRefund 商家拒绝退款（travel.class.php:8523-8571，写）。
func (s *Service) refuseRefund(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	id := req.Params.Get("id")
	if !truthy(id) {
		return respFail(infoAddrFormat)
	}
	uid := s.viewerID(ctx, req)
	if uid == -1 {
		return respFail(infoLoginTimeout)
	}
	rows, ok := s.queryRows(ctx,
		"SELECT o.`id`, o.`ordernum`, o.`userid`, o.`refundtorderstate` FROM `"+s.prefix+"travel_order` o LEFT JOIN `"+
			s.prefix+"travel_store` s ON o.`store` = s.`id` WHERE o.`id` = ? AND s.`userid` = ? AND o.`orderstate` = 8 AND o.`ret-state` = 1",
		id, uid)
	if !ok || len(rows) == 0 {
		return respFail(infoRefundFail)
	}
	// PHP `$results['refundtorderstate']` 用字符串键取数字索引数组 → null → UPDATE 到空串。
	s.execWrite(ctx,
		"UPDATE `"+s.prefix+"travel_order` SET `ret-state` = 0, `orderstate` = '', `ret-ok-date` = ?, `status` = '1' WHERE `id` = ?",
		time.Now().Unix(), id)
	// homemaking[9][103] 语言包缺键 → null → 外层 102 No data!
	return respNoData()
}

// useQuan 消费旅游券（travel.class.php:8703-9004，写）。
func (s *Service) useQuan(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	codes := req.Params.Get("codes")
	m, _ := s.memberInfoOfViewer(req)
	uid := s.viewerID(ctx, req)
	if infoInt(m, "userType") == 2 && !verifyModuleAuthTravel() && infoInt(m, "is_staff") != 1 {
		return respFail(infoStaffRefundFail)
	}
	if !truthy(codes) {
		return respFail(infoQuanEmpty)
	}
	now := time.Now().Unix()
	success := 0
	for _, value := range strings.Split(codes, ",") {
		sub := *req
		sub.Params = url.Values{}
		for k, vs := range req.Params {
			sub.Params[k] = vs
		}
		sub.Params.Set("code", value)
		sub.ParamsEscaped = sub.Params
		verify := s.verifyQuan(&sub)
		// PHP `if(!is_array($verify))`：成功/错误数组都跳过，只有隐式 null
		//（verifyQuan 的 type3 未过期分支）落到消费逻辑；Go 用 102 表示 null。
		// PHP verifyQuan：成功返回字符串、隐式 null 返回 null → !is_array 为真；
		// 错误返回 array(state=200,...) → is_array 为真 → 跳过。
		if verify.State != ajax.StateOK && verify.State != stateNoData {
			continue
		}
		if !s.execWrite(ctx, "UPDATE `"+s.prefix+"travelquan` SET `usedate` = ? WHERE `cardnum` = ?", now, value) {
			continue
		}
		success++
		rows, ok := s.queryRows(ctx,
			"SELECT q.`orderid`, o.`ordernum`, o.`type`, o.`orderprice`, o.`userid`, o.`balance`, o.`payprice`, o.`store` FROM `"+
				s.prefix+"travelquan` q LEFT JOIN `"+s.prefix+"travel_order` o ON o.`id` = q.`orderid` WHERE q.`cardnum` = ?", value)
		if !ok || len(rows) == 0 {
			continue
		}
		r := rows[0]
		orderid, ordernum := r.str("orderid"), r.str("ordernum")
		buyerID := r.str("userid")
		storeRows, _ := s.queryRows(ctx,
			"SELECT `cityid` FROM `"+s.prefix+"travel_store` WHERE `id` = ?", r.str("store"))
		cityID := s.cityID(ctx, req, "")
		if len(storeRows) > 0 {
			cityID = int(phpInt64(storeRows[0].str("cityid")))
		}
		fzFee := s.cityCommissionTravel(ctx, cityID)
		unused := s.countRows(ctx,
			"SELECT `id` FROM `"+s.prefix+"travelquan` WHERE `orderid` = (SELECT `orderid` FROM `"+s.prefix+"travelquan` WHERE `cardnum` = ?) AND `usedate` = 0", value)
		if unused == 0 {
			s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `orderstate` = 3, `ret-state` = 0 WHERE `id` = ?", orderid)
		}
		totalPayPrice := phpFloatVal(r.str("balance")) + phpFloatVal(r.str("payprice"))
		if totalPayPrice > 0 {
			s.refundFreeze(ctx, buyerID, phpFloatString(totalPayPrice))
		}
		logRows, _ := s.queryRows(ctx,
			"SELECT `id`, `amount`, `transaction_id`, `paytype` FROM `"+s.prefix+"pay_log` WHERE `body` = ? AND `state` = 1", ordernum)
		pid, truepayprice := "", 0.0
		if len(logRows) > 0 {
			pid = logRows[0].str("id")
			truepayprice = phpFloatVal(logRows[0].str("amount"))
		}

		totalPrice := phpFloatVal(r.str("orderprice"))
		fee := mathFloor2(totalPrice * travelFeePercent / 100)
		if fee < 0.01 {
			fee = 0
		}
		totalPriceNet, _ := strconv.ParseFloat(strings.TrimSpace(strconv.FormatFloat(totalPrice-fee, 'f', 2, 64)), 64)
		if totalPriceNet < 0.01 {
			totalPriceNet = 0
		}
		_ = fzFee
		_ = truepayprice
		_ = pid

		sellerID := strconv.FormatInt(uid, 10)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` + ? WHERE `id` = ?",
			phpFloatString(totalPriceNet), sellerID)
		usermoney := s.memberField(req, sellerID, "money")
		urlParam := phpSerializeValue(newOmapFrom(
			"service", "member", "template", "orderdetail", "action", "travel", "id", orderid))
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`pid`,`urlParam`,`title`,`ordernum`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', 'shangpinxiaoshou', ?, ?, ?, ?, ?)",
			sellerID, phpFloatString(totalPriceNet), "旅游收入-"+typeNameOf(r.str("type"))+":"+value,
			now, pid, urlParam, infoTravelIncome, ordernum, usermoney)

		fztotal := fee * fzFee / 100
		if fztotal < 0.01 {
			fztotal = 0
		}
		s.execWrite(ctx, "UPDATE `"+s.prefix+"site_city` SET `money` = `money` + ? WHERE `cid` = ?",
			phpFloatString(fztotal), cityID)
		lastID := s.execInsert(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`cityid`,`commission`,`ordertype`,`platform`,`showtype`,`ctype`,`balance`) VALUES (?, '1', ?, ?, ?, ?, ?, 'travel', ?, '1', 'shangpinxiaoshou', ?)",
			sellerID, phpFloatString(totalPriceNet), infoQuanConsumeLog+value, now, cityID,
			phpFloatString(fztotal), phpFloatString(fee-fztotal), usermoney)
		s.substationAmount(ctx, lastID, cityID)
		s.returnPointTravel(req, buyerID, phpFloatString(totalPrice), phpFloatString(totalPriceNet), ordernum, 0)
	}
	if success > 0 {
		return respOK(infoQuanConsumeOK)
	}
	return respFail(infoQuanConsumeFail)
}

const travelFeePercent = 2.0 // $cfg_travelFee（仓库/canary 现值）

func mathFloor2(v float64) float64 {
	return math.Floor(v*100) / 100
}

// execInsert 执行 INSERT 并返回 lastid（dsqlOper(...,"lastid")）。
func (s *Service) execInsert(ctx context.Context, q string, args ...any) int64 {
	if s.db == nil {
		return 0
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0
	}
	return s.lastInsertID(res)
}

// cancelQuan 撤消旅游券（travel.class.php:9010-9142，写）。
func (s *Service) cancelQuan(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	ids := req.Params.Get("ids")
	if !truthy(ids) {
		return respFail(infoQuanEmpty)
	}
	uid := s.viewerID(ctx, req)
	if uid == -1 {
		return respFail(infoLoginTimeout)
	}
	now := time.Now().Unix()
	cityID := s.cityID(ctx, req, "")
	fzFee := s.cityCommissionTravel(ctx, cityID)
	uidStr := strconv.FormatInt(uid, 10)

	for _, value := range strings.Split(ids, ",") {
		rows, ok := s.queryRows(ctx,
			"SELECT q.`cardnum`, o.`id`, o.`orderprice`, o.`userid`, o.`balance`, o.`payprice` FROM `"+s.prefix+"travelquan` q LEFT JOIN `"+
				s.prefix+"travel_order` o ON o.`id` = q.`orderid` LEFT JOIN `"+s.prefix+"travel_store` s ON o.`store` = s.`id` WHERE q.`id` = ? AND s.`uid` = "+uidStr,
			value)
		var r rowVal
		if !ok {
			// PHP：dsqlOper 错误串是 truthy，但字符串偏移取列得到首字符 "{"。
			r = rowVal{vals: map[string]any{
				"cardnum": "{", "id": "{", "orderprice": "{", "userid": "{", "balance": "{", "payprice": "{",
			}}
		} else {
			if len(rows) == 0 {
				continue
			}
			r = rows[0]
		}
		cardnum := r.str("cardnum")
		umoney := phpFloatVal(s.memberField(req, uidStr, "money"))
		orderprice := phpFloatVal(r.str("orderprice"))
		fee := orderprice * travelFeePercent / 100
		if fee < 0.01 {
			fee = 0
		}
		net, _ := strconv.ParseFloat(strings.TrimSpace(strconv.FormatFloat(orderprice-fee, 'f', 2, 64)), 64)
		if umoney < net {
			return respFail(infoQuanBalanceShort)
		}
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` - ? WHERE `id` = ?", phpFloatString(net), uidStr)
		fztotal := fee * fzFee / 100
		if fztotal < 0.01 {
			fztotal = 0
		}
		s.execWrite(ctx, "UPDATE `"+s.prefix+"site_city` SET `money` = `money` - ? WHERE `cid` = ?", phpFloatString(fztotal), cityID)
		lastID := s.execInsert(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`balance`) VALUES (?, '0', ?, ?, ?, 'travel', 'tuikuan', ?)",
			uidStr, phpFloatString(net), infoQuanCancelLog+cardnum, now,
			s.memberField(req, uidStr, "money"))
		s.substationAmount(ctx, lastID, cityID)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travelquan` SET `usedate` = 0 WHERE `id` = ?", value)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `orderstate` = 1 WHERE `id` = ?", r.str("id"))
		buyerID := r.str("userid")
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `freeze` = `freeze` + ? WHERE `id` = ?", phpFloatString(orderprice), buyerID)
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', 'tuikuan', ?)",
			buyerID, phpFloatString(orderprice), infoQuanCancelFreezeLog+cardnum, now,
			s.memberField(req, buyerID, "freeze"))
	}
	return respOK(infoQuanCancelOK)
}

// receipt 计划任务结算（travel.class.php:9253-9476，写）。
func (s *Service) receipt(req *ajax.Request) ajax.Response {
	ctx := context.Background()
	if req.HTTP != nil {
		ctx = req.HTTP.Context()
	}
	id := req.Params.Get("id")
	if !truthy(id) {
		return respFail(infoAddrFormat)
	}
	rows, ok := s.queryRows(ctx,
		"SELECT o.`id`, o.`ordernum`, o.`procount`, o.`orderprice`, o.`balance`, o.`payprice`, o.`userid`, o.`type`, o.`proid` FROM `"+
			s.prefix+"travel_order` o WHERE o.`id` = ? AND o.`orderstate` = 1", id)
	if !ok || len(rows) == 0 {
		return respFail(infoRefundFail)
	}
	r := rows[0]
	now := time.Now().Unix()
	s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_order` SET `orderstate` = '3' WHERE `id` = "+numericSQL(id))

	ordernum, orderid, buyerID := r.str("ordernum"), r.str("id"), r.str("userid")
	typ := r.str("type")
	productID := r.str("proid")
	if typ == "1" || typ == "2" {
		info, _ := s.queryRows(ctx,
			"SELECT `ticketid` FROM `"+s.prefix+"travel_ticketinfo` WHERE `id` = ?", productID)
		if len(info) > 0 {
			productID = info[0].str("ticketid")
		}
	} else if typ == "3" {
		info, _ := s.queryRows(ctx,
			"SELECT `hotelid` FROM `"+s.prefix+"travel_hotelroom` WHERE `id` = ?", productID)
		if len(info) > 0 {
			productID = info[0].str("hotelid")
		}
	}
	detail := detailCall(req, productID, s.visaDetail)
	if typ == "1" {
		detail = detailCall(req, productID, s.ticketDetail)
	} else if typ == "2" {
		detail = detailCall(req, productID, s.agencyDetail)
	} else if typ == "3" {
		detail = detailCall(req, productID, s.hotelDetail)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"travel_hotelroom` SET `valid` = 0 WHERE `id` = ?", r.str("proid"))
	}
	sellerID := asString(fieldOf(fieldOf(detail, "store"), "userid"))
	pid := s.payLogID(ctx, ordernum)
	totalPayPrice := phpFloatVal(r.str("balance")) + phpFloatVal(r.str("payprice"))
	urlParam := phpSerializeValue(newOmapFrom(
		"service", "member", "type", "user", "template", "orderdetail", "action", "travel", "id", orderid))
	if totalPayPrice > 0 {
		ms := phpFloatString(totalPayPrice)
		s.refundFreeze(ctx, buyerID, ms)
		balance := s.memberField(req, buyerID, "money")
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`pid`,`urlParam`,`title`,`ordernum`,`balance`) VALUES (?, '0', ?, ?, ?, 'travel', 'xiaofei', ?, ?, ?, ?, ?)",
			buyerID, ms, infoPayOrderLog+ordernum, now, pid, urlParam,
			infoTravelSpend+typeNameOf(typ), ordernum, balance)
	}
	s.execWrite(ctx, "UPDATE `"+s.prefix+"travelquan` SET `usedate` = ? WHERE `orderid` = ?", now, orderid)

	fee := totalPayPrice * travelFeePercent / 100
	if fee < 0.01 {
		fee = 0
	}
	net, _ := strconv.ParseFloat(strings.TrimSpace(strconv.FormatFloat(totalPayPrice-fee, 'f', 2, 64)), 64)
	cityID := s.cityID(ctx, req, "")
	fzFee := s.cityCommissionTravel(ctx, cityID)
	fztotal := fee * fzFee / 100
	if fztotal < 0.01 {
		fztotal = 0
	}
	if net > 0 {
		ms := phpFloatString(net)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"member` SET `money` = `money` + ? WHERE `id` = ?", ms, sellerID)
		balance := s.memberField(req, sellerID, "money")
		sellerURLParam := phpSerializeValue(newOmapFrom(
			"service", "member", "template", "orderdetail", "action", "travel", "id", orderid))
		s.execWrite(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`ordertype`,`ctype`,`pid`,`urlParam`,`title`,`ordernum`,`balance`) VALUES (?, '1', ?, ?, ?, 'travel', 'shangpinxiaoshou', ?, ?, ?, ?, ?)",
			sellerID, ms, infoPayOrderLog+ordernum, now, pid, sellerURLParam,
			"旅游频道收入-"+typeNameOf(typ), ordernum, balance)
		s.execWrite(ctx, "UPDATE `"+s.prefix+"site_city` SET `money` = `money` + ? WHERE `cid` = ?", phpFloatString(fztotal), cityID)
		lastID := s.execInsert(ctx,
			"INSERT INTO `"+s.prefix+"member_money` (`userid`, `type`, `amount`, `info`, `date`,`cityid`,`commission`,`ordertype`,`showtype`,`ctype`) VALUES (?, '1', ?, ?, ?, ?, ?, 'travel', '1', 'shangpinxiaoshou')",
			sellerID, ms, infoQuanConsumeLog+ordernum, now, cityID, phpFloatString(fztotal))
		s.substationAmount(ctx, lastID, cityID)
	}
	// PHP 形参错位：bAmount=$uid（卖家 uid），buid 缺省 0 → 商家入账积分分支不触发。
	s.returnPointTravel(req, buyerID, phpFloatString(totalPayPrice), sellerID, ordernum, 0)
	return respOK(infoReceiptOK)
}

// numericSQL 复刻 PHP 裸拼数值表达式：白名单内保留原文交 MySQL 求值；
// 白名单外（请求可控的注入形态）PHP 侧 SQL 报错，这里退化为 0。
func numericSQL(s string) string {
	if mysqlNumericExpr(s) {
		return s
	}
	return "0"
}

const (
	infoQuanEmpty           = "请输入要消费的旅游券密码！"
	infoQuanBalanceShort    = "您的账户余额不足，无法撤消，请先充值！"
	infoQuanCancelLog       = "撤消旅游券："
	infoQuanCancelFreezeLog = "旅游券撤消后冻结："
	infoQuanConsumeLog      = "旅游券消费："
)
