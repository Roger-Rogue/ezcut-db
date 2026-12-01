-- 0001 โครงตั้งต้นของ ezcut_db = ร่าง v2 (18 พ.ย. 2569) ที่ใช้ย้ายข้อมูลจากระบบเดิม
-- ฐานข้อมูลที่มีตาราง owners อยู่แล้ว (ย้ายข้อมูลมาแล้ว) ตัวรัน migration ถือว่าผ่านขั้นนี้ ไม่รันซ้ำ
--
-- หลักการ (รายละเอียดใน docs/ezcut_db_design.md)
-- 1. ไม่มี procedure / view / trigger / event: logic ทั้งหมดอยู่ใน Go ใช้ SQL แบบ parameter
-- 2. id ทุกตัวเป็น BIGINT UNSIGNED ที่ Go สร้าง (snowflake: ms ตั้งแต่ 2026-01-01 | node 10 bit | seq 12 bit)
--    ไม่มี AUTO_INCREMENT; ข้อมูลที่ย้ายมาใช้ id เดิม (ต่ำกว่า 2^31); API ส่ง id เป็น string เสมอ
-- 3. เงินเป็น DECIMAL: ยอด DECIMAL(14,2) / ราคาจ่าย DECIMAL(12,2) / เปอร์เซ็นต์ DECIMAL(6,2)
-- 4. เวลาเป็น DATETIME(3) เวลาไทย (Asia/Bangkok) ทั้งระบบ
-- 5. งวดเก่าอยู่ตารางเดียวกับงวดปัจจุบัน ไม่มีการย้ายไป his_* หรือคัดลอกกลับ
-- 6. บรรทัดโพยเก็บทุกอย่างที่ใช้คิดเงินไว้ตั้งแต่ตอนบันทึก (ราคาจ่าย ส่วนลด เลขอั้น ยอดจ่ายถ้าถูก)
-- 7. ยอดรวมต่อเลขและต่อสมาชิกอัปเดตใน transaction เดียวกับการบันทึก หน้าสรุปอ่านจากยอดรวม ไม่ต้องรวมใหม่
-- 8. ทุกแถวโยงไปหาเว็บ (site) ได้ผ่านเจ้าของ (owner)


-- ===================================================================== ข้อมูลอ้างอิง

CREATE TABLE bet_types (
  id          TINYINT UNSIGNED NOT NULL,
  code        VARCHAR(20) CHARACTER SET ascii NOT NULL,
  name        VARCHAR(50) NOT NULL,
  position    ENUM('top','bottom','both') NOT NULL,      -- เดิม bt_type top / bottom / top+bottom
  digits      TINYINT UNSIGNED NOT NULL,
  is_toad     TINYINT(1) NOT NULL DEFAULT 0,             -- โต๊ด: เลขเก็บแบบเรียงหลัก
  sort_order  TINYINT UNSIGNED NOT NULL,
  is_active   TINYINT(1) NOT NULL DEFAULT 1,
  PRIMARY KEY (id),
  UNIQUE KEY uq_bet_types_code (code),
  CONSTRAINT ck_bet_types_digits CHECK (digits BETWEEN 1 AND 3)
) ENGINE=InnoDB;

INSERT INTO bet_types (id, code, name, position, digits, is_toad, sort_order) VALUES
  (1, '3top', '3 บน', 'top', 3, 0, 1),
  (2, '3tod', '3 โต๊ด', 'top', 3, 1, 2),
  (3, '2top', '2 บน', 'top', 2, 0, 3),
  (4, '2tod', '2 โต๊ด', 'top', 2, 1, 4),
  (5, 'run_top', 'วิ่งบน', 'top', 1, 0, 5),
  (6, '3bottom', '3 ล่าง', 'both', 3, 0, 6),
  (7, '2bottom', '2 ล่าง', 'bottom', 2, 0, 7),
  (8, 'run_bottom', 'วิ่งล่าง', 'bottom', 1, 0, 8),
  (9, '3front', '3 หน้า', 'both', 3, 0, 9),
  (10, '3back', '3 ท้าย', 'both', 3, 0, 10);

-- เมนูที่ให้สิทธิ์พนักงานได้ (เจ้าของได้ทุกเมนู สมาชิกได้ตามบทบาท กำหนดใน Go)
CREATE TABLE menus (
  code        VARCHAR(50) CHARACTER SET ascii NOT NULL,
  name        VARCHAR(100) NOT NULL,
  group_name  VARCHAR(50) NOT NULL,
  for_role    ENUM('staff','member','sub_member') NOT NULL,
  sort_order  SMALLINT UNSIGNED NOT NULL,
  PRIMARY KEY (code)
) ENGINE=InnoDB;

-- ===================================================================== เว็บ (หลายแบรนด์ในระบบเดียว)

CREATE TABLE sites (
  id          BIGINT UNSIGNED NOT NULL,
  code        VARCHAR(30) CHARACTER SET ascii NOT NULL,
  name        VARCHAR(100) NOT NULL,
  is_active   TINYINT(1) NOT NULL DEFAULT 1,
  created_at  DATETIME(3) NOT NULL,
  updated_at  DATETIME(3) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_sites_code (code)
) ENGINE=InnoDB;

-- หลายโดเมนต่อเว็บ: โดเมนโดนบล็อกก็เปลี่ยนที่ตารางนี้ ไม่ต้องแก้โค้ด
CREATE TABLE site_domains (
  domain      VARCHAR(253) CHARACTER SET ascii NOT NULL,
  site_id     BIGINT UNSIGNED NOT NULL,
  is_primary  TINYINT(1) NOT NULL DEFAULT 0,
  is_active   TINYINT(1) NOT NULL DEFAULT 1,
  created_at  DATETIME(3) NOT NULL,
  PRIMARY KEY (domain),
  KEY ix_site_domains_site (site_id),
  CONSTRAINT fk_site_domains_site FOREIGN KEY (site_id) REFERENCES sites (id)
) ENGINE=InnoDB;

CREATE TABLE site_settings (
  site_id            BIGINT UNSIGNED NOT NULL,
  brand_name         VARCHAR(100) NOT NULL,
  logo_url           VARCHAR(500) NULL,
  favicon_url        VARCHAR(500) NULL,
  theme              JSON NULL,                         -- สี ฟอนต์ ฯลฯ
  marquee_text       TEXT NULL,
  contact_links      JSON NULL,
  enabled_menus      JSON NULL,
  deposit_bank_text  VARCHAR(500) NULL,                 -- เดิม service_setting 5
  min_deposit        DECIMAL(14,2) NOT NULL DEFAULT 0,  -- เดิม service_setting 6
  ai_scan_price      DECIMAL(14,2) NOT NULL DEFAULT 2000.00,
  default_draw_time  TIME NOT NULL DEFAULT '22:30:00',  -- เดิม systemconfig 7
  updated_at         DATETIME(3) NULL,
  updated_by_master_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (site_id),
  CONSTRAINT fk_site_settings_site FOREIGN KEY (site_id) REFERENCES sites (id)
) ENGINE=InnoDB;

-- ทีม master (หลังบ้านรวมของทุกเว็บ)
CREATE TABLE masters (
  id                  BIGINT UNSIGNED NOT NULL,
  code                VARCHAR(30) NOT NULL,
  name                VARCHAR(100) NOT NULL,
  password_enc        VARCHAR(512) NULL,                -- เข้ารหัสแบบถอดกลับได้ (ดูรหัสผ่านได้เหมือนเดิม) key อยู่ใน env ไม่อยู่ใน DB
  password_scheme     ENUM('rsa','aes_gcm') NULL,       -- rsa = ค่าที่ย้ายมาจากระบบเดิม, aes_gcm = เขียนใหม่โดย Go
  is_active           TINYINT(1) NOT NULL DEFAULT 1,
  login_fail_count    SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  last_login_fail_at  DATETIME(3) NULL,
  last_login_at       DATETIME(3) NULL,
  created_at          DATETIME(3) NOT NULL,
  updated_at          DATETIME(3) NULL,
  deleted_at          DATETIME(3) NULL,
  active_code         VARCHAR(30) GENERATED ALWAYS AS (IF(deleted_at IS NULL, code, NULL)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_masters_active_code (active_code)
) ENGINE=InnoDB;

-- ===================================================================== เจ้าของ (เจ้ามือ) และผู้ใช้

CREATE TABLE owners (
  id                BIGINT UNSIGNED NOT NULL,
  site_id           BIGINT UNSIGNED NOT NULL,
  code              VARCHAR(30) NOT NULL,               -- ใช้ใน URL ล็อกอิน
  name              VARCHAR(100) NOT NULL,
  credit_balance    DECIMAL(14,2) NOT NULL DEFAULT 0,   -- เปลี่ยนได้ทางเดียวคือคู่กับ credit_ledger
  is_test           TINYINT(1) NOT NULL DEFAULT 0,      -- เดิมดูจากชื่อ 'test'
  is_active         TINYINT(1) NOT NULL DEFAULT 1,
  current_round_id  BIGINT UNSIGNED NULL,               -- งวดปัจจุบัน (เดิม MAX(cl_id))
  created_at        DATETIME(3) NOT NULL,
  created_by_master_id BIGINT UNSIGNED NULL,
  updated_at        DATETIME(3) NULL,
  updated_by_master_id BIGINT UNSIGNED NULL,
  deleted_at        DATETIME(3) NULL,
  active_code       VARCHAR(30) GENERATED ALWAYS AS (IF(deleted_at IS NULL, code, NULL)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_owners_active_code (active_code),     -- ไม่ซ้ำทั้งแพลตฟอร์ม (รอยืนยัน)
  KEY ix_owners_site (site_id),
  CONSTRAINT fk_owners_site FOREIGN KEY (site_id) REFERENCES sites (id)
) ENGINE=InnoDB;

-- เดิม system_settings (EAV) แยกเป็นคอลัมน์
CREATE TABLE owner_settings (
  owner_id             BIGINT UNSIGNED NOT NULL,
  members_enabled      TINYINT(1) NOT NULL DEFAULT 1,   -- stg 1 เปิดให้สมาชิกใช้งาน
  staff_can_bet_closed TINYINT(1) NOT NULL DEFAULT 1,   -- stg 2 พนักงานแทงเลขเต็มได้
  auto_accept_members  TINYINT(1) NOT NULL DEFAULT 0,   -- stg 3 รับโพยอัตโนมัติ
  entry_rows           SMALLINT UNSIGNED NOT NULL DEFAULT 100, -- stg 10
  entry_cols           SMALLINT UNSIGNED NOT NULL DEFAULT 100, -- stg 11
  login_fail_limit     SMALLINT UNSIGNED NOT NULL DEFAULT 5,   -- stg 12
  updated_at           DATETIME(3) NULL,
  updated_by_user_id   BIGINT UNSIGNED NULL,
  PRIMARY KEY (owner_id),
  CONSTRAINT fk_owner_settings_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

-- เดิม service_setting: ค่าบริการต่องวด
CREATE TABLE owner_fee_settings (
  owner_id          BIGINT UNSIGNED NOT NULL,
  mode              ENUM('flat','percent') NOT NULL,
  flat_per_round    DECIMAL(14,2) NOT NULL DEFAULT 0,   -- sf 8
  pct_kept          DECIMAL(6,2) NOT NULL DEFAULT 0,    -- sf 1 % ของยอดรับไว้
  pct_betout_top    DECIMAL(6,2) NOT NULL DEFAULT 0,    -- sf 2 % ของยอดแทงออกบน
  pct_betout_bottom DECIMAL(6,2) NOT NULL DEFAULT 0,    -- sf 3 % ของยอดแทงออกล่าง
  per_user          DECIMAL(14,2) NOT NULL DEFAULT 0,   -- sf 4 บาทต่อคน
  updated_at        DATETIME(3) NULL,
  updated_by_master_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (owner_id),
  CONSTRAINT fk_owner_fee_settings_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

-- เดิม lottery_price_full: ยอดรับสูงสุดต่อเลขต่องวด (รวมทุกคน) แยกตามประเภท ไม่มีแถว = ไม่จำกัด
CREATE TABLE owner_bet_caps (
  owner_id        BIGINT UNSIGNED NOT NULL,
  bet_type_id     TINYINT UNSIGNED NOT NULL,
  max_per_number  DECIMAL(14,2) NOT NULL,               -- 0 = สมาชิกแทงประเภทนี้ไม่ได้
  updated_at      DATETIME(3) NULL,
  updated_by_user_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (owner_id, bet_type_id),
  CONSTRAINT fk_owner_bet_caps_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_owner_bet_caps_bt FOREIGN KEY (bet_type_id) REFERENCES bet_types (id)
) ENGINE=InnoDB;

CREATE TABLE users (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  role                ENUM('owner','staff','member','sub_member') NOT NULL,
  code                VARCHAR(30) NOT NULL,
  name                VARCHAR(100) NOT NULL,
  password_enc        VARCHAR(512) NULL,                -- เข้ารหัสแบบถอดกลับได้ (เจ้าของ / master ดูรหัสผ่านได้เหมือนเดิม)
  password_scheme     ENUM('rsa','aes_gcm') NULL,
  parent_id           BIGINT UNSIGNED NULL,             -- สมาชิกย่อย -> สมาชิก (เอเย่นต์)
  auto_accept         TINYINT(1) NOT NULL DEFAULT 0,    -- รับโพยอัตโนมัติ
  current_rate_set_id BIGINT UNSIGNED NULL,
  is_active           TINYINT(1) NOT NULL DEFAULT 1,
  login_fail_count    SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  last_login_fail_at  DATETIME(3) NULL,
  last_login_at       DATETIME(3) NULL,
  last_login_ip       VARCHAR(45) CHARACTER SET ascii NULL,
  remark              VARCHAR(500) NULL,
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  updated_at          DATETIME(3) NULL,
  updated_by_user_id  BIGINT UNSIGNED NULL,
  deleted_at          DATETIME(3) NULL,
  active_code         VARCHAR(30) GENERATED ALWAYS AS (IF(deleted_at IS NULL, code, NULL)) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uq_users_owner_active_code (owner_id, active_code),
  KEY ix_users_owner_role (owner_id, role),
  KEY ix_users_parent (parent_id),
  CONSTRAINT fk_users_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_users_parent FOREIGN KEY (parent_id) REFERENCES users (id),
  CONSTRAINT ck_users_parent CHECK ((role = 'sub_member') = (parent_id IS NOT NULL))
) ENGINE=InnoDB;

CREATE TABLE staff_permissions (
  user_id     BIGINT UNSIGNED NOT NULL,
  menu_code   VARCHAR(50) CHARACTER SET ascii NOT NULL,
  created_at  DATETIME(3) NOT NULL,
  created_by_user_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (user_id, menu_code),
  CONSTRAINT fk_staff_permissions_user FOREIGN KEY (user_id) REFERENCES users (id),
  CONSTRAINT fk_staff_permissions_menu FOREIGN KEY (menu_code) REFERENCES menus (code)
) ENGINE=InnoDB;

-- session ล็อกอิน (แทน Laravel session + usertoken) เก็บแค่ hash ของ token
CREATE TABLE auth_sessions (
  token_hash    BINARY(32) NOT NULL,                    -- SHA-256 ของ token
  site_id       BIGINT UNSIGNED NOT NULL,               -- ต้องตรงกับเว็บของ Host ที่เรียก
  owner_id      BIGINT UNSIGNED NULL,
  user_id       BIGINT UNSIGNED NULL,
  master_id     BIGINT UNSIGNED NULL,                   -- master ที่เข้ามาดูแทนเจ้าของ
  created_at    DATETIME(3) NOT NULL,
  last_seen_at  DATETIME(3) NOT NULL,
  expires_at    DATETIME(3) NOT NULL,
  revoked_at    DATETIME(3) NULL,
  ip            VARCHAR(45) CHARACTER SET ascii NULL,
  user_agent    VARCHAR(300) NULL,
  PRIMARY KEY (token_hash),
  KEY ix_auth_sessions_user (user_id),
  KEY ix_auth_sessions_master (master_id),
  KEY ix_auth_sessions_expires (expires_at),
  CONSTRAINT ck_auth_sessions_actor CHECK (user_id IS NOT NULL OR master_id IS NOT NULL)
) ENGINE=InnoDB;

-- ===================================================================== ราคาจ่าย (ทั้งของสมาชิกและเจ้ามือแทงออก)
-- แก้ราคา = สร้างชุดใหม่ ชุดเก่าไม่ถูกแก้ (โพยอ้างชุดที่ใช้ตอนบันทึก)

CREATE TABLE dealers (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  kind                ENUM('in_system','external') NOT NULL,
  name                VARCHAR(100) NOT NULL,
  target_owner_id     BIGINT UNSIGNED NULL,             -- เจ้ามือในระบบ (อาจอยู่ต่างเว็บ)
  target_user_id      BIGINT UNSIGNED NULL,             -- บัญชีที่รับโพยฝั่งปลายทาง
  target_user_code    VARCHAR(30) NULL,                 -- รหัส / รหัสผ่านที่เจ้าของกรอกไว้ ตรวจกับปลายทางทุกครั้งที่ส่ง (เหมือนเดิม)
  target_password_enc VARCHAR(512) NULL,
  target_password_scheme ENUM('rsa','aes_gcm') NULL,
  current_rate_set_id BIGINT UNSIGNED NULL,
  remark              VARCHAR(400) NULL,
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  updated_at          DATETIME(3) NULL,
  deleted_at          DATETIME(3) NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  KEY ix_dealers_owner (owner_id),
  CONSTRAINT fk_dealers_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_dealers_target_owner FOREIGN KEY (target_owner_id) REFERENCES owners (id),
  CONSTRAINT fk_dealers_target_user FOREIGN KEY (target_user_id) REFERENCES users (id),
  CONSTRAINT ck_dealers_kind CHECK ((kind = 'in_system') = (target_owner_id IS NOT NULL))
) ENGINE=InnoDB;

CREATE TABLE rate_sets (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  user_id             BIGINT UNSIGNED NULL,             -- ราคาสมาชิก / ราคาตั้งสู้ของเจ้าของ
  dealer_id           BIGINT UNSIGNED NULL,             -- ราคาเจ้ามือที่แทงออก
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  legacy_group        VARCHAR(20) CHARACTER SET ascii NULL,  -- pr_group_number / bpr_group_number เดิม
  PRIMARY KEY (id),
  KEY ix_rate_sets_user (user_id, created_at),
  KEY ix_rate_sets_dealer (dealer_id, created_at),
  CONSTRAINT fk_rate_sets_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_rate_sets_user FOREIGN KEY (user_id) REFERENCES users (id),
  CONSTRAINT fk_rate_sets_dealer FOREIGN KEY (dealer_id) REFERENCES dealers (id),
  CONSTRAINT ck_rate_sets_subject CHECK ((user_id IS NULL) <> (dealer_id IS NULL))
) ENGINE=InnoDB;

CREATE TABLE rate_set_items (
  rate_set_id   BIGINT UNSIGNED NOT NULL,
  bet_type_id   TINYINT UNSIGNED NOT NULL,
  pay_rate      DECIMAL(12,2) NOT NULL,                 -- จ่ายกี่บาทต่อ 1 บาท
  discount_pct  DECIMAL(6,2) NOT NULL,                  -- ส่วนลด %
  PRIMARY KEY (rate_set_id, bet_type_id),
  CONSTRAINT fk_rate_set_items_set FOREIGN KEY (rate_set_id) REFERENCES rate_sets (id),
  CONSTRAINT fk_rate_set_items_bt FOREIGN KEY (bet_type_id) REFERENCES bet_types (id)
) ENGINE=InnoDB;

ALTER TABLE users ADD CONSTRAINT fk_users_rate_set FOREIGN KEY (current_rate_set_id) REFERENCES rate_sets (id);
ALTER TABLE dealers ADD CONSTRAINT fk_dealers_rate_set FOREIGN KEY (current_rate_set_id) REFERENCES rate_sets (id);

-- ===================================================================== งวด

CREATE TABLE rounds (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  period_date         DATE NOT NULL,                    -- วันหวยออก
  close_at            DATETIME NOT NULL,                -- period_date + เวลาปิดรับ
  auto_close          TINYINT(1) NOT NULL DEFAULT 1,    -- ปิดเองเมื่อถึง close_at (Go เช็กตอนบันทึก ไม่ต้องมี job)
  status              ENUM('open','closed','checked','cancelled') NOT NULL,
  staff_can_bet       TINYINT(1) NOT NULL DEFAULT 1,    -- เดิม user_get_ticket
  is_temp_closed      TINYINT(1) NOT NULL DEFAULT 0,    -- ปิดรับชั่วคราว
  temp_closed_at      DATETIME(3) NULL,
  temp_closed_by_user_id BIGINT UNSIGNED NULL,
  draw_time           TIME NULL,
  ai_scan_enabled     TINYINT(1) NOT NULL DEFAULT 0,
  ai_scan_price       DECIMAL(14,2) NULL,
  ai_scan_at          DATETIME(3) NULL,
  ai_scan_by_user_id  BIGINT UNSIGNED NULL,
  reopen_count        SMALLINT UNSIGNED NOT NULL DEFAULT 0,
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  closed_at           DATETIME(3) NULL,
  closed_by_user_id   BIGINT UNSIGNED NULL,
  checked_at          DATETIME(3) NULL,
  checked_by_user_id  BIGINT UNSIGNED NULL,
  cancelled_at        DATETIME(3) NULL,
  cancelled_by_user_id BIGINT UNSIGNED NULL,
  purged_at           DATETIME(3) NULL,                 -- ลบข้อมูลแทงแล้ว (เก็บ 2 เดือน) แถวงวดและเรื่องเงินยังอยู่
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  KEY ix_rounds_owner_period (owner_id, period_date),
  KEY ix_rounds_purge (purged_at, period_date),
  KEY ix_rounds_status_close (status, close_at),
  CONSTRAINT fk_rounds_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

ALTER TABLE owners ADD CONSTRAINT fk_owners_current_round FOREIGN KEY (current_round_id) REFERENCES rounds (id);

-- เลขอั้น / เลขเต็ม / เลขเฝ้าระวัง ของงวด: แถวละเลข (เดิมเป็นข้อความคั่นจุลภาคใน lottery_full)
-- เลขเต็มอัตโนมัติ (ยอดถึงเพดาน) ไม่ต้องเขียนลงตารางนี้: ดูจาก round_number_totals เทียบ owner_bet_caps
CREATE TABLE round_number_limits (
  round_id        BIGINT UNSIGNED NOT NULL,
  bet_type_id     TINYINT UNSIGNED NOT NULL,
  number          VARCHAR(3) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,  -- โต๊ดเก็บแบบเรียงหลัก
  kind            ENUM('reduced','closed','watch') NOT NULL,  -- อั้น (จ่ายลด) / เต็ม (ไม่รับ) / เฝ้าระวัง
  pay_pct         DECIMAL(6,2) NULL,                    -- reduced: จ่ายกี่ % ของปกติ
  pay_rate        DECIMAL(12,2) NULL,                   -- reduced แบบบาท: จ่ายกี่บาทต่อ 1 บาท ทุกคนเท่ากัน
  created_at      DATETIME(3) NOT NULL,
  created_by_user_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (round_id, bet_type_id, number, kind),
  CONSTRAINT fk_round_number_limits_round FOREIGN KEY (round_id) REFERENCES rounds (id),
  CONSTRAINT fk_round_number_limits_bt FOREIGN KEY (bet_type_id) REFERENCES bet_types (id),
  CONSTRAINT ck_round_number_limits_number CHECK (number REGEXP '^[0-9]{1,3}$')
) ENGINE=InnoDB;

-- ผลรางวัล (ตรวจซ้ำได้ เขียนทับ revision เพิ่ม; ประวัติการแก้อยู่ใน audit_logs)
CREATE TABLE round_results (
  round_id        BIGINT UNSIGNED NOT NULL,
  first3          CHAR(3) CHARACTER SET ascii NOT NULL,  -- 3 ตัวท้ายรางวัลที่ 1
  last2           CHAR(2) CHARACTER SET ascii NOT NULL,  -- 2 ตัวล่าง
  front3_1        CHAR(3) CHARACTER SET ascii NULL,
  front3_2        CHAR(3) CHARACTER SET ascii NULL,
  back3_1         CHAR(3) CHARACTER SET ascii NULL,
  back3_2         CHAR(3) CHARACTER SET ascii NULL,
  revision        SMALLINT UNSIGNED NOT NULL DEFAULT 1,
  entered_at      DATETIME(3) NOT NULL,
  entered_by_user_id BIGINT UNSIGNED NULL,
  legacy_info     JSON NULL,
  PRIMARY KEY (round_id),
  CONSTRAINT fk_round_results_round FOREIGN KEY (round_id) REFERENCES rounds (id)
) ENGINE=InnoDB;

-- เลขที่ถูกรางวัลของแต่ละประเภท คำนวณจาก round_results ตอนบันทึกผล
CREATE TABLE round_winning_numbers (
  round_id        BIGINT UNSIGNED NOT NULL,
  bet_type_id     TINYINT UNSIGNED NOT NULL,
  number          VARCHAR(3) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  PRIMARY KEY (round_id, bet_type_id, number),
  CONSTRAINT fk_round_winning_numbers_round FOREIGN KEY (round_id) REFERENCES rounds (id)
) ENGINE=InnoDB;

-- ===================================================================== โพย

CREATE TABLE tickets (
  id                  BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  user_id             BIGINT UNSIGNED NOT NULL,         -- คนแทง (สมาชิก / สมาชิกย่อย)
  entered_by_user_id  BIGINT UNSIGNED NULL,             -- คนกรอก (เจ้าของ / พนักงาน / ตัวเอง)
  source              ENUM('fast','new','scan','transfer','import') NOT NULL,
  status              ENUM('pending','accepted','edited','returned') NOT NULL,
  rate_set_id         BIGINT UNSIGNED NULL,             -- ราคาสมาชิกตอนบันทึก
  parent_rate_set_id  BIGINT UNSIGNED NULL,             -- ราคาเอเย่นต์ (สมาชิกย่อย)
  line_count          SMALLINT UNSIGNED NOT NULL,
  total_amount        DECIMAL(14,2) NOT NULL,           -- ยอดตอนแทง
  total_effective     DECIMAL(14,2) NOT NULL,           -- ยอดหลังแก้ / คืน
  raw_input           JSON NULL,                        -- สิ่งที่พิมพ์มา (แทน ticket_detail)
  client_request_id   BINARY(16) NULL,                  -- กันกดส่งซ้ำ (แทน sp_DeleteDuplicateTickets)
  transfer_id         BIGINT UNSIGNED NULL,             -- โพยที่รับมาจากการแทงออกของเจ้ามืออื่น
  created_at          DATETIME(3) NOT NULL,
  updated_at          DATETIME(3) NULL,
  updated_by_user_id  BIGINT UNSIGNED NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_tickets_client_request (client_request_id),
  KEY ix_tickets_round_user (round_id, user_id, status),
  KEY ix_tickets_round_created (round_id, created_at),
  KEY ix_tickets_user_created (user_id, created_at),
  CONSTRAINT fk_tickets_round FOREIGN KEY (round_id) REFERENCES rounds (id),
  CONSTRAINT fk_tickets_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_tickets_user FOREIGN KEY (user_id) REFERENCES users (id),
  CONSTRAINT fk_tickets_rate_set FOREIGN KEY (rate_set_id) REFERENCES rate_sets (id),
  CONSTRAINT fk_tickets_parent_rate_set FOREIGN KEY (parent_rate_set_id) REFERENCES rate_sets (id)
) ENGINE=InnoDB;

-- บรรทัดโพย: เขียนครั้งเดียวตอนบันทึก เก็บทุกค่าที่ใช้คิดเงิน
--   payout_if_win = ROUND(pay_rate x amount_effective, 2), ถ้าเป็นเลขอั้นแบบ % คูณ IFNULL(reduced_pay_pct, 50) / 100
--   (เลขอั้นแบบบาท: pay_rate คือราคาบาทของเลขอั้นแล้ว และ reduced_pay_pct = 100)
CREATE TABLE ticket_lines (
  id                  BIGINT UNSIGNED NOT NULL,
  ticket_id           BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  user_id             BIGINT UNSIGNED NOT NULL,
  status              ENUM('pending','accepted','edited','returned') NOT NULL,  -- ตามโพย
  entry_no            SMALLINT UNSIGNED NOT NULL DEFAULT 0,    -- แถวที่พิมพ์ใน raw_input
  bet_type_id         TINYINT UNSIGNED NOT NULL,
  number              VARCHAR(3) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  amount              DECIMAL(12,2) NOT NULL,           -- ยอดตอนแทง
  amount_effective    DECIMAL(12,2) NOT NULL,           -- ยอดที่รับจริง (แก้ / ยกเลิก / คืนแล้ว = 0)
  is_reduced          TINYINT(1) NOT NULL DEFAULT 0,    -- เลขอั้น (เดิม is_full)
  reduced_mode        ENUM('percent','baht') NULL,
  reduced_pay_pct     DECIMAL(6,2) NULL,
  pay_rate            DECIMAL(12,2) NOT NULL,
  discount_pct        DECIMAL(6,2) NOT NULL,
  discount_amount     DECIMAL(14,2) NOT NULL,
  payout_if_win       DECIMAL(14,2) NOT NULL,
  parent_pay_rate     DECIMAL(12,2) NULL,               -- ราคาเอเย่นต์ (ใช้คิดส่วนต่าง)
  parent_discount_pct DECIMAL(6,2) NULL,
  parent_discount_amount DECIMAL(14,2) NULL,
  parent_payout_if_win DECIMAL(14,2) NULL,
  is_win              TINYINT(1) NOT NULL DEFAULT 0,
  is_changed          TINYINT(1) NOT NULL DEFAULT 0,
  PRIMARY KEY (id),
  KEY ix_ticket_lines_ticket (ticket_id),
  KEY ix_ticket_lines_round_number (round_id, bet_type_id, number),
  KEY ix_ticket_lines_round_user (round_id, user_id),
  CONSTRAINT fk_ticket_lines_ticket FOREIGN KEY (ticket_id) REFERENCES tickets (id),
  CONSTRAINT fk_ticket_lines_bt FOREIGN KEY (bet_type_id) REFERENCES bet_types (id),
  CONSTRAINT ck_ticket_lines_number CHECK (number REGEXP '^[0-9]{1,3}$'),
  CONSTRAINT ck_ticket_lines_amount CHECK (amount >= 0 AND amount_effective >= 0)
) ENGINE=InnoDB;

-- ===================================================================== แทงออก

CREATE TABLE betouts (
  id                  BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  dealer_id           BIGINT UNSIGNED NULL,
  status              ENUM('draft','sent','cancelled') NOT NULL,
  send_method         ENUM('web','print','file') NULL,
  dealer_rate_set_id  BIGINT UNSIGNED NULL,             -- ตรึงราคาเจ้ามือตอนส่ง (เดิมใช้ราคาปัจจุบันเสมอ)
  sent_at             DATETIME(3) NULL,
  sent_by_user_id     BIGINT UNSIGNED NULL,
  cancelled_at        DATETIME(3) NULL,
  cancelled_by_user_id BIGINT UNSIGNED NULL,
  remark              VARCHAR(400) NULL,
  created_at          DATETIME(3) NOT NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  KEY ix_betouts_round (round_id, status),
  KEY ix_betouts_dealer (dealer_id),
  CONSTRAINT fk_betouts_round FOREIGN KEY (round_id) REFERENCES rounds (id),
  CONSTRAINT fk_betouts_owner FOREIGN KEY (owner_id) REFERENCES owners (id),
  CONSTRAINT fk_betouts_dealer FOREIGN KEY (dealer_id) REFERENCES dealers (id),
  CONSTRAINT fk_betouts_rate_set FOREIGN KEY (dealer_rate_set_id) REFERENCES rate_sets (id)
) ENGINE=InnoDB;

CREATE TABLE betout_lines (
  id                  BIGINT UNSIGNED NOT NULL,
  betout_id           BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  bet_type_id         TINYINT UNSIGNED NOT NULL,
  number              VARCHAR(3) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  amount              DECIMAL(12,2) NOT NULL,           -- ยอดที่ส่ง (ยกเลิก / ปลายทางไม่รับ = 0)
  original_amount     DECIMAL(12,2) NULL,               -- เดิม price_old
  payout_pct          DECIMAL(6,2) NOT NULL DEFAULT 100,-- ปลายทางเป็นเลขอั้น จ่ายกี่ % (ใช้คิดยอดถูก)
  pay_rate            DECIMAL(12,2) NULL,               -- จากชุดราคาเจ้ามือที่ตรึงตอนส่ง (ร่าง / ยกเลิก = NULL)
  discount_pct        DECIMAL(6,2) NULL,
  discount_amount     DECIMAL(14,2) NULL,               -- ROUND(amount x discount_pct / 100, 2)
  payout_if_win       DECIMAL(14,2) NULL,               -- ROUND(ROUND(amount x pay_rate, 2) x payout_pct / 100, 2)
  is_win              TINYINT(1) NOT NULL DEFAULT 0,
  is_changed          TINYINT(1) NOT NULL DEFAULT 0,
  PRIMARY KEY (id),
  KEY ix_betout_lines_betout (betout_id),
  KEY ix_betout_lines_round_number (round_id, bet_type_id, number),
  CONSTRAINT fk_betout_lines_betout FOREIGN KEY (betout_id) REFERENCES betouts (id),
  CONSTRAINT fk_betout_lines_bt FOREIGN KEY (bet_type_id) REFERENCES bet_types (id),
  CONSTRAINT ck_betout_lines_number CHECK (number REGEXP '^[0-9]{1,3}$')
) ENGINE=InnoDB;

-- ส่งโพยแทงออกเข้าเจ้ามืออื่นในระบบ (รวมข้ามเว็บ) ผ่านตารางนี้ที่เดียว
-- transfer_uid สร้างโดยฝั่งส่ง (UUIDv7) กดซ้ำได้โพยเดียว
CREATE TABLE transfers (
  id                  BIGINT UNSIGNED NOT NULL,
  transfer_uid        BINARY(16) NOT NULL,
  betout_id           BIGINT UNSIGNED NOT NULL,
  source_site_id      BIGINT UNSIGNED NOT NULL,
  source_owner_id     BIGINT UNSIGNED NOT NULL,
  target_site_id      BIGINT UNSIGNED NOT NULL,
  target_owner_id     BIGINT UNSIGNED NOT NULL,
  target_round_id     BIGINT UNSIGNED NULL,
  target_user_id      BIGINT UNSIGNED NULL,
  target_ticket_id    BIGINT UNSIGNED NULL,
  status              ENUM('accepted','rejected','reverted') NOT NULL,
  target_close_at     DATETIME NULL,                    -- หลังเวลานี้ส่งซ้ำไม่ได้
  created_at          DATETIME(3) NOT NULL,
  reverted_at         DATETIME(3) NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_transfers_uid (transfer_uid),
  KEY ix_transfers_betout (betout_id),
  KEY ix_transfers_target_ticket (target_ticket_id),
  CONSTRAINT fk_transfers_betout FOREIGN KEY (betout_id) REFERENCES betouts (id)
) ENGINE=InnoDB;

-- ===================================================================== ยอดรวม (อัปเดตใน transaction เดียวกับการบันทึก)

-- ต่อเลข: หน้าสรุป รับไว้ เช็กเพดาน (SELECT ... FOR UPDATE แถวนี้ตอนบันทึก กันรับเกินเมื่อบันทึกพร้อมกัน)
CREATE TABLE round_number_totals (
  round_id          BIGINT UNSIGNED NOT NULL,
  bet_type_id       TINYINT UNSIGNED NOT NULL,
  number            VARCHAR(3) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  accepted_amount   DECIMAL(14,2) NOT NULL DEFAULT 0,   -- โพยรับแล้ว (accepted / edited)
  pending_amount    DECIMAL(14,2) NOT NULL DEFAULT 0,   -- โพยรอยืนยัน (นับเข้าเพดานด้วย)
  reduced_amount    DECIMAL(14,2) NOT NULL DEFAULT 0,   -- ส่วนที่เป็นเลขอั้น (รับแล้ว)
  sent_amount       DECIMAL(14,2) NOT NULL DEFAULT 0,   -- แทงออกที่ส่งแล้ว
  line_count        INT UNSIGNED NOT NULL DEFAULT 0,
  PRIMARY KEY (round_id, bet_type_id, number)
) ENGINE=InnoDB;

-- ต่อสมาชิก: รายงานต่อคน ยอดเก็บ/จ่าย ยอดรวมหน้า master ส่วนต่างเอเย่นต์ (เฉพาะโพยรับแล้ว)
CREATE TABLE round_member_totals (
  round_id              BIGINT UNSIGNED NOT NULL,
  user_id               BIGINT UNSIGNED NOT NULL,
  bet_type_id           TINYINT UNSIGNED NOT NULL,
  amount                DECIMAL(14,2) NOT NULL DEFAULT 0,
  discount_amount       DECIMAL(14,2) NOT NULL DEFAULT 0,
  win_amount            DECIMAL(14,2) NOT NULL DEFAULT 0,
  parent_discount_amount DECIMAL(14,2) NOT NULL DEFAULT 0,
  parent_win_amount     DECIMAL(14,2) NOT NULL DEFAULT 0,
  line_count            INT UNSIGNED NOT NULL DEFAULT 0,
  PRIMARY KEY (round_id, user_id, bet_type_id)
) ENGINE=InnoDB;

-- ===================================================================== เงินของเจ้าของ

-- ค่าบริการต่องวด: ตัดได้ครั้งเดียวต่องวด (PRIMARY KEY round_id) เดิมมีงวดที่โดนตัดซ้ำ
CREATE TABLE round_fee_charges (
  round_id            BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  mode                ENUM('flat','percent') NOT NULL,
  base_kept           DECIMAL(14,2) NOT NULL DEFAULT 0,
  base_betout_top     DECIMAL(14,2) NOT NULL DEFAULT 0,
  base_betout_bottom  DECIMAL(14,2) NOT NULL DEFAULT 0,
  user_count          INT UNSIGNED NOT NULL DEFAULT 0,
  rate_kept           DECIMAL(6,2) NOT NULL DEFAULT 0,
  rate_betout_top     DECIMAL(6,2) NOT NULL DEFAULT 0,
  rate_betout_bottom  DECIMAL(6,2) NOT NULL DEFAULT 0,
  rate_per_user       DECIMAL(14,2) NOT NULL DEFAULT 0,
  amount              DECIMAL(14,2) NOT NULL,
  balance_after       DECIMAL(14,2) NULL,
  charged_at          DATETIME(3) NOT NULL,
  charged_by_user_id  BIGINT UNSIGNED NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (round_id),
  KEY ix_round_fee_charges_owner (owner_id, charged_at),
  CONSTRAINT fk_round_fee_charges_round FOREIGN KEY (round_id) REFERENCES rounds (id)
) ENGINE=InnoDB;

CREATE TABLE round_reopens (
  id                  BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  fee                 DECIMAL(14,2) NOT NULL DEFAULT 0,
  balance_after       DECIMAL(14,2) NULL,
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  KEY ix_round_reopens_round (round_id),
  CONSTRAINT fk_round_reopens_round FOREIGN KEY (round_id) REFERENCES rounds (id)
) ENGINE=InnoDB;

CREATE TABLE credit_topups (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  amount              DECIMAL(14,2) NOT NULL,           -- รวมเศษสตางค์ที่สุ่มให้ไม่ซ้ำ
  status              ENUM('pending','approved','cancelled') NOT NULL,
  is_direct_add       TINYINT(1) NOT NULL DEFAULT 0,    -- master เติมให้เอง
  bank_text           VARCHAR(500) NULL,
  transfer_date       DATE NULL,
  transfer_time       TIME NULL,
  remark              VARCHAR(500) NULL,
  requested_at        DATETIME(3) NOT NULL,
  requested_by_user_id BIGINT UNSIGNED NULL,
  decided_at          DATETIME(3) NULL,
  decided_by_master_id BIGINT UNSIGNED NULL,
  legacy_info         JSON NULL,
  PRIMARY KEY (id),
  KEY ix_credit_topups_owner (owner_id, requested_at),
  KEY ix_credit_topups_status (status, requested_at),
  CONSTRAINT fk_credit_topups_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

-- สมุดบัญชีเครดิต: ทุกการเปลี่ยน owners.credit_balance ต้องมีแถวที่นี่ใน transaction เดียวกัน
CREATE TABLE credit_ledger (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  kind                ENUM('opening','topup','service_fee','ai_scan','reopen','adjust','refund') NOT NULL,
  amount              DECIMAL(14,2) NOT NULL,           -- บวก = เข้า, ลบ = ออก
  balance_after       DECIMAL(14,2) NULL,               -- ข้อมูลเก่าบางแถวไม่รู้ยอดคงเหลือ
  round_id            BIGINT UNSIGNED NULL,
  topup_id            BIGINT UNSIGNED NULL,
  note                VARCHAR(300) NULL,
  created_at          DATETIME(3) NOT NULL,
  created_by_user_id  BIGINT UNSIGNED NULL,
  created_by_master_id BIGINT UNSIGNED NULL,
  PRIMARY KEY (id),
  KEY ix_credit_ledger_owner (owner_id, created_at),
  KEY ix_credit_ledger_round (round_id),
  CONSTRAINT fk_credit_ledger_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

-- ===================================================================== ข้อความ งาน AI บันทึกการกระทำ

CREATE TABLE contact_messages (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  direction           ENUM('to_master','to_owner') NOT NULL,
  sender_user_id      BIGINT UNSIGNED NULL,
  sender_master_id    BIGINT UNSIGNED NULL,
  sender_name         VARCHAR(100) NULL,
  body                TEXT NOT NULL,
  created_at          DATETIME(3) NOT NULL,
  read_at             DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY ix_contact_messages_owner (owner_id, created_at),
  KEY ix_contact_messages_unread (direction, read_at),
  CONSTRAINT fk_contact_messages_owner FOREIGN KEY (owner_id) REFERENCES owners (id)
) ENGINE=InnoDB;

-- ข้อความวิ่ง: body เป็นข้อความธรรมดา (เดิมเป็น HTML ดิบ เสี่ยง XSS)
CREATE TABLE announcements (
  id                  BIGINT UNSIGNED NOT NULL,
  site_id             BIGINT UNSIGNED NULL,             -- NULL = ทุกเว็บ
  title               VARCHAR(255) NOT NULL,
  body                TEXT NOT NULL,
  starts_at           DATETIME(3) NOT NULL,
  ends_at             DATETIME(3) NOT NULL,
  is_active           TINYINT(1) NOT NULL DEFAULT 0,
  show_on             SET('quick','new','scan') NOT NULL,
  show_to             SET('owner','staff','member','sub_member') NOT NULL,
  created_at          DATETIME(3) NOT NULL,
  created_by_master_id BIGINT UNSIGNED NULL,
  updated_at          DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY ix_announcements_active (is_active, starts_at, ends_at)
) ENGINE=InnoDB;

-- คิวอ่านโพยด้วย AI (worker แยก ไม่ให้รอ AI ค้าง request)
CREATE TABLE slip_scans (
  id                  BIGINT UNSIGNED NOT NULL,
  owner_id            BIGINT UNSIGNED NOT NULL,
  round_id            BIGINT UNSIGNED NOT NULL,
  requested_by_user_id BIGINT UNSIGNED NOT NULL,
  status              ENUM('queued','running','done','failed') NOT NULL,
  image_path          VARCHAR(500) NOT NULL,
  result              JSON NULL,
  cost_usd            DECIMAL(10,4) NULL,
  error               VARCHAR(500) NULL,
  created_at          DATETIME(3) NOT NULL,
  started_at          DATETIME(3) NULL,
  finished_at         DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY ix_slip_scans_status (status, created_at),
  KEY ix_slip_scans_owner (owner_id, created_at)
) ENGINE=InnoDB;

CREATE TABLE audit_logs (
  id                  BIGINT UNSIGNED NOT NULL,
  site_id             BIGINT UNSIGNED NULL,
  owner_id            BIGINT UNSIGNED NULL,
  actor_user_id       BIGINT UNSIGNED NULL,
  actor_master_id     BIGINT UNSIGNED NULL,
  action              VARCHAR(60) CHARACTER SET ascii NOT NULL,
  entity              VARCHAR(40) CHARACTER SET ascii NOT NULL,
  entity_id           BIGINT UNSIGNED NULL,
  detail              JSON NULL,
  ip                  VARCHAR(45) CHARACTER SET ascii NULL,
  created_at          DATETIME(3) NOT NULL,
  PRIMARY KEY (id),
  KEY ix_audit_logs_owner (owner_id, created_at),
  KEY ix_audit_logs_entity (entity, entity_id)
) ENGINE=InnoDB;
