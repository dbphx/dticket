// Probes VNPay's merchant_webapi (querydr / refund) directly, signed like backend/internal/payments/vnpay.go.
// Usage (repo root): VNPAY_ENV_FILE=.env node tools/dev/vnpay/api.mjs querydr <TxnRef> <yyyyMMddHHmmss pay CreateDate>
//                    VNPAY_ENV_FILE=.env node tools/dev/vnpay/api.mjs refund <TxnRef> <CreateDate> <TransactionNo> <amountVND> [02|03]
//                    VNPAY_ENV_FILE=.env node tools/dev/vnpay/api.mjs probe   (empty / partial bodies: where the API stops)
// Prints the response without vnp_SecureHash, and whether the response is signed and the signature checks.
import { randomUUID } from 'node:crypto';
import { env, sign, vnDate } from './lib.mjs';

const e = env();
const API = process.env.API ?? e.VNPAY_API_URL ?? 'https://sandbox.vnpaytest.vn/merchant_webapi/api/transaction';
const QUERY_FIELDS = ['vnp_RequestId', 'vnp_Version', 'vnp_Command', 'vnp_TmnCode', 'vnp_TxnRef', 'vnp_TransactionDate', 'vnp_CreateDate', 'vnp_IpAddr', 'vnp_OrderInfo'];
const REFUND_FIELDS = ['vnp_RequestId', 'vnp_Version', 'vnp_Command', 'vnp_TmnCode', 'vnp_TransactionType', 'vnp_TxnRef', 'vnp_Amount',
  'vnp_TransactionNo', 'vnp_TransactionDate', 'vnp_CreateBy', 'vnp_CreateDate', 'vnp_IpAddr', 'vnp_OrderInfo'];
const QUERY_RESP = ['vnp_ResponseId', 'vnp_Command', 'vnp_ResponseCode', 'vnp_Message', 'vnp_TmnCode', 'vnp_TxnRef', 'vnp_Amount', 'vnp_BankCode',
  'vnp_PayDate', 'vnp_TransactionNo', 'vnp_TransactionType', 'vnp_TransactionStatus', 'vnp_OrderInfo', 'vnp_PromotionCode', 'vnp_PromotionAmount'];
const REFUND_RESP = QUERY_RESP.slice(0, 13);

async function post(body) {
  const r = await fetch(API, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
  const text = await r.text(); let j; try { j = JSON.parse(text); } catch { return { http: r.status, nonJson: text.slice(0, 120) }; }
  return { http: r.status, j };
}
function report(name, { http, j, nonJson }, respFields) {
  if (!j) return console.log(name.padEnd(30), http, 'non-JSON', nonJson);
  const { vnp_SecureHash: h, ...rest } = j;
  const v = (k) => (j[k] === undefined || j[k] === null ? '' : String(j[k]));
  const ok = h ? sign(respFields.map(v).join('|')) === String(h).toLowerCase() : null;
  console.log(name.padEnd(30), http, JSON.stringify(rest), h ? `signed, signature ${ok ? 'OK' : 'MISMATCH'}` : 'UNSIGNED');
}
const base = (cmd) => ({ vnp_RequestId: randomUUID().replace(/-/g, ''), vnp_Version: '2.1.0', vnp_Command: cmd, vnp_TmnCode: e.VNPAY_TMN_CODE,
  vnp_CreateDate: vnDate(), vnp_IpAddr: '127.0.0.1' });

const [cmd, ...a] = process.argv.slice(2);
if (cmd === 'querydr') {
  const req = { ...base('querydr'), vnp_TxnRef: a[0], vnp_TransactionDate: a[1], vnp_OrderInfo: 'Truy van ' + a[0] };
  req.vnp_SecureHash = sign(QUERY_FIELDS.map((k) => req[k]).join('|'));
  report('querydr ' + a[0], await post(req), QUERY_RESP);
} else if (cmd === 'refund') {
  const req = { ...base('refund'), vnp_TransactionType: a[4] ?? '02', vnp_TxnRef: a[0], vnp_Amount: String(Number(a[3]) * 100),
    vnp_OrderInfo: 'Hoan tien ' + a[0], vnp_TransactionNo: a[2], vnp_TransactionDate: a[1], vnp_CreateBy: 'system' };
  req.vnp_SecureHash = sign(REFUND_FIELDS.map((k) => req[k]).join('|'));
  report('refund ' + a[0], await post(req), REFUND_RESP);
} else if (cmd === 'probe') {
  report('empty body {}', await post({}), QUERY_RESP);
  report('only vnp_Command', await post({ vnp_Command: 'querydr' }), QUERY_RESP);
  const full = { ...base('querydr'), vnp_TxnRef: 'NOSUCHREF', vnp_TransactionDate: vnDate(), vnp_OrderInfo: 'Truy van' };
  report('all fields, hash "00"', await post({ ...full, vnp_SecureHash: '00' }), QUERY_RESP);
  report('all fields, TmnCode XXXXXXXX', await post({ ...full, vnp_TmnCode: 'XXXXXXXX', vnp_SecureHash: '00' }), QUERY_RESP);
  const signed = { ...full }; signed.vnp_SecureHash = sign(QUERY_FIELDS.map((k) => signed[k]).join('|'));
  report('all fields, correctly signed', await post(signed), QUERY_RESP);
} else {
  console.error('usage: api.mjs querydr|refund|probe …'); process.exitCode = 2;
}
