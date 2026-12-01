# ezcut-db

service ตัวเดียวในระบบ ezcut ที่แตะ MySQL (ฐานข้อมูล `ezcut_db`) ให้ ezcut-core เรียกผ่าน gRPC
เป็นส่วนหนึ่งของระบบ ezcut (แทนระบบหวย godenegg168)

```
browser ──WebSocket──▶ ezcut-core ──gRPC──▶ ezcut-db ──▶ MySQL
                                   └─gRPC──▶ ezcut-ai
```

- logic เงินและ transaction อยู่ที่นี่ เป็นคำสั่งระดับงาน (เช่น บันทึกโพย ตรวจผล ส่งแทงออก) ไม่ใช่ CRUD ทีละตาราง
- core ทำหน้าที่ตัวกลาง: ตรวจ session แปลง/เข้ารหัสข้อมูลที่ส่งให้ browser แล้วเรียก service นี้
- ไม่มี procedure / view / trigger ใน DB ใช้ SQL แบบ parameter เท่านั้น (ระบบเดิมมี SQL injection หลายจุด)

ออกแบบฐานข้อมูลไว้ที่ [docs/ezcut_db_design.md](docs/ezcut_db_design.md)

## สถานะ

- [x] โครง service: เชื่อม MySQL (เวลาไทย, sql_mode เข้มงวด), gRPC + health + token, id แบบ snowflake
- [x] migration: โครงตั้งต้น (ร่าง v2) + ตัดของที่เหลือจากระบบเดิม (29 พ.ย. 2569)
- [x] รหัสผ่าน AES-256-GCM ถอดกลับได้ (เจ้าของ/master ดูรหัสผ่านได้) และตัวแปลงจาก RSA ของระบบเดิม
- [x] AuthService: ล็อกอิน / master / ตรวจ session / ออกจากระบบ / เปลี่ยนรหัสผ่าน (กติกาตามระบบเดิม)
- [x] SiteService: ชื่อแบรนด์ ธีม ข้อความวิ่ง ของเว็บ (หน้าล็อกอินใช้ก่อนล็อกอิน)
- [x] RoundService.GetCurrentRound: งวดปัจจุบัน + ผู้เรียกแทงได้ไหม (rounds.CanBet ใช้ซ้ำตอนบันทึกโพย) ปิดอัตโนมัติเมื่อเลยเวลา, GetPrize / ListRounds (ดูผล งวดย้อนหลัง)
- คำสั่งที่ต้องล็อกอินรับ `Caller` (caller.proto) จาก core: id, role, owner_id, permissions ทุกงานต้องจำกัดข้อมูลด้วย owner_id นี้
- [x] BetService: หน้าแทงโพย พรีวิว บันทึก รายการที่แทงแล้ว ยกเลิกบรรทัด (สูตรเงินตาม procedure เดิม, ล็อกยอดต่อเลขกันรับเกินเพดาน, ลองใหม่เมื่อ deadlock)
- [x] SummaryService: ดูเลขทั้งหมด แทงเข้า/รับไว้/แทงออก ทั้งเว็บ (อ่านจาก round_number_totals) และรายคน ป๊อปอัพรายคน/โพยแทงออก (1 ธ.ค.)
- [x] QueueService: คิวโพยรอยืนยัน รับ/คืนโพยหลายใบ ย้ายยอดรวมใน transaction เดียวกัน เฉพาะใบที่ยังรอ งวดตรวจแล้วทำไม่ได้ (1 ธ.ค.)
- [x] RoundAdminService: หน้าสถานะหวย เปิดหวย ปิดรับ ปิดชั่วคราว เปิด/ปิดรับพนักงาน ย้อนตรวจใหม่ ปิดงวด ยกเลิก (6 ชม.) AI สแกน (หักเครดิต + credit_ledger) และหน้าเลขเต็ม เลขอั้น (GetLimits/SaveLimits แทนที่ทั้งชุด) บันทึก audit_logs (1 ธ.ค.)
- [x] TicketService: ดูโพย ยอดรายคน (ยอดสรุปเป็นใบ) ใบโพย สรุปตามประเภท รับ/คืนโพยทั้งใบ (คืนโพยที่รับแล้วย้อนยอดรวม) ราคาเอเย่นต์ฝั่งเจ้าของ (1 ธ.ค.)
- [x] ตรวจหวย (RoundAdminService.GetCheckInfo / CheckRound): ผลรางวัล + เลขที่ถูก + ธงถูกของโพยและแทงออก + ยอดถูกต่อสมาชิก + ค่าบริการครั้งเดียวต่องวด ใน transaction เดียว (1 ธ.ค.)
- [x] BetoutService (ช่วงแรก): บันทึก / รายการ / ใบ / ส่งแบบพิมพ์-ไฟล์ (ตรึงราคาเจ้ามือ) / ยกเลิก / สรุปตามเจ้ามือ ยอดส่งแล้วปรับ sent_amount ใน transaction (1 ธ.ค.)
- [x] SummaryService.GetCutPlan (ตัดเลข คิดจำนวนเต็มสตางค์) / GetFightGrid (สู้บน/สู้ล่าง พอร์ตสูตรเดิม เทสต์ชุดเดียวกับ mock ของหน้าบ้าน) (1 ธ.ค.)
- [x] SettingsService (ตั้งค่า / ยอดอั้น / ราคาตั้งสู้ / ราคาสมาชิก + ราคาสมาชิกย่อยของเอเย่นต์) , MemberService (สมาชิก เพิ่ม/แก้/ลบแบบซ่อน/ปลดล็อก/รหัสถัดไป) และ StaffService (พนักงาน + สิทธิ์เมนู พนักงานแก้สิทธิ์ตัวเองไม่ได้) (1 ธ.ค.)
- [x] DealerAdminService: หน้าเจ้ามือแทงออก (ในระบบ = ตรวจชื่อเว็บ + บัญชีปลายทางตอนผูก ไม่เก็บรหัสผ่าน, นอกระบบ = ชื่อ + เว็บไซต์, ราคาชุดใหม่ทุกครั้ง) (1 ธ.ค.)
- [x] ส่งผ่านเว็บ (transfers): คำนวณก่อนส่ง, โพยฝั่งรับด้วยตัวบันทึกโพยตัวเดียวกัน, ส่งใหม่/ยกเลิก/ฝั่งรับคืนโพย ทำยอดอีกฝั่งเป็น 0 ใน transaction เดียว (1 ธ.ค.)
- [x] เมนูเอเย่นต์ฝั่งสมาชิก: AgentService (สมาชิกย่อยของตัวเอง) + TicketService.ListAgentDiff (ส่วนต่าง) (1 ธ.ค.)
- [x] หน้าย้อนหลังฝั่งเจ้าของ: ดูหวยย้อนหลัง (RoundService.ListRounds history_only/from/to) + โหมดดูย้อนหลัง (RPC อ่านรับ round_id ผ่าน rounds.LoadView) + ดูโพยย้อนหลัง (TicketService.ListHistoryTickets) (1 ธ.ค.)
- [x] CreditService: รายการเครดิต (credit_ledger) และแจ้งเติมเงิน (credit_topups เศษสตางค์สุ่มไม่ซ้ำ) (1 ธ.ค.)
- [x] master: เครดิต (ยืนยัน/ยกเลิก/แก้ยอด/เพิ่มเอง ลง credit_ledger) + MasterService (อัตราค่าบริการ, ตั้งค่าทั่วไป) (2 ธ.ค.)
- [x] master จัดการลูกค้า: MasterService ListOwners/GetOwner/SaveOwner (เว็บใหม่ได้ค่าตั้งต้นแบบเดิม)/DeleteOwner (ปิดและซ่อน) (2 ธ.ค.)
- [x] master รายงาน: SummaryReport (งวดล่าสุดของแต่ละเว็บ ค่าบริการสูตรตรวจหวย roundadmin.EstimateFee) / HistoryReport (round_fee_charges) (2 ธ.ค.)
- [ ] บริการที่เหลือ: แก้โพย (รอผู้ใช้ตัดสิน), master (แอดมิน โฆษณา), ติดต่อ — กติกาเดิมสรุปไว้ที่ docs/legacy_notes.md
- รหัสเว็บ (owners.code) ห้ามชนชื่อหน้าเว็บ: `internal/ownercode` (หน้า master ที่สร้าง/แก้เจ้าของต้องเรียก) ไฟล์แก้รายที่ชนอยู่ `docs/sql/2026-12-01_rename_reserved_owner_code.sql` (ผู้ใช้รันเอง)

## คำสั่ง

```sh
go build -o bin/ezcut-db.exe ./cmd/ezcut-db

ezcut-db migrate status          # ดูว่ารันขั้นไหนแล้ว
ezcut-db migrate up              # รันขั้นที่ยังไม่ได้รัน
ezcut-db passwords convert -rsa-key <ไฟล์ private key ระบบเดิม>          # ลองแปลง ไม่เขียน
ezcut-db passwords convert -rsa-key <ไฟล์> -apply                        # เขียนจริง
ezcut-db keygen -write .env      # สร้าง EZCUT_DB_PASSWORD_KEY ลง .env (ไม่ทับของเดิม)
ezcut-db devseed                 # ลบ/สร้างฐานข้อมูลทดสอบใหม่ด้วยข้อมูลสมมุติ (ชื่อ DB ใน EZCUT_DB_DSN ต้องลงท้าย _test)
ezcut-db serve                   # เปิด gRPC (ต้องรัน migration ครบก่อน)
```

ค่าตั้งอ่านจาก env หรือ `.env` ในโฟลเดอร์ที่รัน ดูตัวอย่างใน [.env.example](.env.example)

| env | ค่าเริ่มต้น | ใช้ทำอะไร |
|---|---|---|
| `EZCUT_DB_DSN` | `root@tcp(127.0.0.1:3306)/ezcut_db` | MySQL (Laragon ในเครื่อง) |
| `EZCUT_DB_ADDR` | `127.0.0.1:7102` | ที่อยู่ gRPC ที่ core เรียก |
| `EZCUT_DB_TOKEN` | - | ต้องตั้งถ้าฟังนอกเครื่อง core ส่ง `authorization: Bearer <token>` |
| `EZCUT_DB_NODE` | `1` | เลข node ของ id (0-1023) ezcut-db หลายตัวที่เขียน DB เดียวกันต้องไม่ซ้ำกัน |
| `EZCUT_DB_SESSION_IDLE` | `2h` | session หมดอายุเมื่อไม่ได้ใช้งานเกินเท่านี้ (ใช้แล้วเลื่อนออกไป) |
| `EZCUT_DB_PASSWORD_KEY` | - | key AES-256 (base64) เข้ารหัสรหัสผ่าน **สำรองไว้ key หาย = ถอดรหัสผ่านไม่ได้อีก** |
| `EZCUT_DB_TEST_DSN` | - | เทสต์ที่ใช้ MySQL ชื่อ DB ต้องลงท้าย `_test` |

## gRPC ที่ core เรียก

สัญญาอยู่ที่ `proto/ezcut/db/v1/` โค้ดที่สร้างแล้วอยู่ใน `gen/` core import `github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1` ได้เลย
แก้ proto แล้วสร้างโค้ดใหม่ด้วย `buf lint && buf generate`

- error เป็น gRPC status ข้อความภาษาไทยแสดงผู้ใช้ได้ และมี `google.rpc.ErrorInfo` (domain `ezcut-db`) บอกเหตุผลเป็นรหัส เช่น `TEMP_CLOSED`
- ฟังที่ `127.0.0.1:7102` ถ้าฟังที่อื่นต้องตั้ง `EZCUT_DB_TOKEN` แล้ว core ส่ง metadata `authorization: Bearer <token>` (health check ไม่ต้องใช้)

### AuthService (`auth.proto`)

| rpc | ทำอะไร |
|---|---|
| `Login` | ผู้ใช้ของเว็บเจ้ามือ คืน token + ตัวตน (Actor) ล็อกอินใหม่แล้ว session เก่าหลุด (ยกเว้นเว็บทดสอบ) |
| `MasterLogin` | ผู้ดูแลระบบ มีหลาย session ได้ |
| `CheckSession` | ตรวจ token ทุกครั้งที่ core ต้องการตัวตน ต่ออายุแบบเลื่อน ถูกระงับ / ปิดรับชั่วคราว มีผลทันที |
| `Logout` | ปิด session |
| `ChangePassword` | ต้องใส่รหัสเก่าถูก แล้ว session อื่นของคนนี้หลุด |

กติกาตามระบบเดิม (LoginController / CustomAuthMiddleware): ใส่รหัสผิดครบ `owner_settings.login_fail_limit` ครั้ง (ไม่ตั้ง = 5) ล็อกจนแอดมินปลด,
เจ้าของปิดการใช้งานสมาชิกแล้วสมาชิกเข้าไม่ได้, พนักงานที่ยังไม่มีสิทธิ์เข้าไม่ได้, ปิดรับชั่วคราวแล้วทุกคนยกเว้นเจ้าของเข้าไม่ได้และถูกพาออก
สิทธิ์พนักงานใน Actor เป็นรหัสหน้าของระบบเดิม (`menus.code` เช่น `lottery_summary`) หน้าบ้านจับคู่กับเมนูด้วยช่อง `legacy`

## migration

ไฟล์อยู่ใน `migrations/` ชื่อ `NNNN_ชื่อ.sql` ฝังไว้ใน binary จดที่รันแล้วในตาราง `schema_migrations`

| ขั้น | ทำอะไร |
|---|---|
| 0001 baseline | โครงตั้งต้น = ร่าง v2 ที่ใช้ย้ายข้อมูล DB ที่มีตาราง `owners` แล้วถือว่าผ่านขั้นนี้ ไม่รันซ้ำ |
| 0002 drop_legacy | ตัด `legacy_info` / `legacy_group` และรหัส/รหัสผ่านปลายทางของเจ้ามือในระบบ (ผูกด้วย `target_user_id` อย่างเดียว) |
| 0003 role_flags | `users.role` เป็นตัวอักษรเดียว O = เจ้าของ, A = พนักงาน, M = สมาชิก, S = สมาชิกย่อย (มี CHECK) |
| 0004 role_flags_menus_announcements | `menus.for_role` (A/M/S) และ `announcements.show_to` (เช่น `OAMS`) เป็นตัวอักษรแบบเดียวกัน |
| 0005 drop_password_scheme | เลิกใช้รหัสผ่าน RSA: ต้องแปลงด้วย `passwords convert -apply` ให้หมดก่อน ตัวรันเช็กให้และหยุดถ้ายังเหลือ |
| 0006 dealer_web_address | เว็บไซต์ของเจ้ามือนอกระบบ (หน้าเจ้ามือแทงออก) เจ้ามือที่ย้ายมายังไม่มีค่า (ของเดิมอยู่ใน legacy_info ที่ 0002 ตัดแล้ว) |

ขั้นตอนตอนย้ายระบบจริง: สร้าง DB ด้วยร่าง v2 + ย้ายข้อมูล (`ezcut_db_draft/v2`) → `migrate up` → `passwords convert -apply` → `migrate up`
DDL ของ MySQL commit ทันที ถ้าขั้นไหนพังกลางทาง ตัวรันบอกคำสั่งที่พัง ให้แก้แล้วรันต่อจากจุดนั้นเอง

## เทสต์

```sh
EZCUT_DB_TEST_DSN='root@tcp(127.0.0.1:3306)/ezcut_db_test' go test ./...
```

เทสต์ที่ใช้ MySQL สร้างฐานข้อมูลชั่วคราว `ezcut_db_test_<สุ่ม>` ใส่ข้อมูลสมมุติ แล้วลบทิ้งเมื่อจบ ไม่ตั้ง env = ข้ามเทสต์กลุ่มนี้
ไฟล์เทสต์ (`*_test.go`) อยู่ใน .gitignore เก็บไว้ในเครื่อง

## โครงสร้าง

| ที่ | หน้าที่ |
|---|---|
| `cmd/ezcut-db` | คำสั่ง serve / migrate / passwords / keygen |
| `migrations/`, `migrations.go` | ไฟล์ migration (ฝังใน binary) และเงื่อนไขก่อนรันแต่ละขั้น |
| `internal/migrate` | ตัวรัน migration (แยกคำสั่ง SQL, baseline, precondition) |
| `internal/store` | เปิด pool MySQL และ transaction |
| `internal/secret` | เข้ารหัสรหัสผ่าน AES-256-GCM ผูกกับแถว และถอด RSA ของระบบเดิม (ใช้ตอนแปลงเท่านั้น) |
| `internal/passwords` | แปลงรหัสผ่าน RSA → AES-256-GCM |
| `internal/ids` | id แบบ snowflake (ms ตั้งแต่ 2026-01-01 / node 10 bit / ลำดับ 12 bit) |
| `internal/auth` | AuthService: ล็อกอิน session เปลี่ยนรหัสผ่าน |
| `internal/site` | SiteService: ข้อมูลเว็บ |
| `internal/rounds` | RoundService และกติกาใครแทงได้ตอนไหน (CanBet) |
| `internal/bets` | BetService: กติกาเลขเต็ม/เลขอั้น/เพดาน (rules.go ไม่แตะ DB) และการบันทึกโพย, QueueService (queue.go) รับ/คืนโพย |
| `internal/summary` | SummaryService: ดูเลขทั้งหมด (อ่านอย่างเดียว) |
| `internal/tickets` | TicketService: ดูโพย ใบโพย ยอดรายคน สรุปตามประเภท รับ/คืนโพยทั้งใบ |
| `internal/betout` | BetoutService: แทงออก ส่ง ยกเลิก สรุปตามเจ้ามือ |
| `internal/settings` | SettingsService: ค่าตั้งของเว็บ ยอดอั้น ชุดราคา (ตั้งสู้ / สมาชิก) |
| `internal/members` | MemberService + StaffService + AgentService: จัดการสมาชิก พนักงาน สิทธิ์เมนู สมาชิกย่อยของเอเย่นต์ |
| `internal/dealers` | DealerAdminService: หน้าเจ้ามือแทงออก |
| `internal/credit` | CreditService: รายการเครดิต แจ้งเติมเงิน และงานเครดิตของ master |
| `internal/master` | MasterService: อัตราค่าบริการ ตั้งค่าทั่วไป จัดการลูกค้า |
| `internal/roundadmin` | RoundAdminService: หน้าสถานะหวยและปุ่มเปลี่ยนสถานะงวด |
| `internal/access` | ตรวจสิทธิ์จาก Caller (เจ้าของ / พนักงานตาม menus.code) |
| `internal/ownercode` | รหัสเว็บที่ใช้ไม่ได้ (ชน path ของหน้าเว็บ / core) |
| `internal/money` | เงินเป็นสตางค์ (int64) ปัดแบบ ROUND ของ MySQL |
| `internal/roles` | ค่า role ตัวอักษรเดียว (O/A/M/S) ↔ Role ของ API |
| `internal/devseed` | ฐานข้อมูลสำหรับทดสอบทั้งสาย (ข้อมูลสมมุติ) |
| `proto/`, `gen/` | สัญญา gRPC และโค้ดที่สร้างจากสัญญา |
| `internal/server` | gRPC server: health และ token |
| `internal/testdb` | สร้างฐานข้อมูลทดสอบชั่วคราว |
| `internal/testfx` | ข้อมูลตั้งต้นของเทสต์ (สมมุติ) และ CheckTotals ตรวจยอดรวมตรงกับบรรทัดโพย |
