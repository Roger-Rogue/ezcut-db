-- 0002 ตัดของที่เหลือจากระบบเดิม (ผู้ใช้สั่ง 29 พ.ย. 2569)
--
-- 1. legacy_info / legacy_group: ใช้แค่ไล่ย้อนตอนย้ายข้อมูล ระบบใหม่ไม่ใช้
-- 3. เจ้ามือในระบบผูกกับบัญชีปลายทางด้วย target_user_id อย่างเดียว
--    ระบบเดิมเก็บรหัส/รหัสผ่านของบัญชีปลายทางไว้ล็อกอินแทนตอนส่งผ่านเว็บ ระบบใหม่อยู่ใน DB เดียวกัน ไม่ต้องเก็บ
--    (หน้าเจ้ามือแทงออกยังให้กรอกรหัส/รหัสผ่านของปลายทางตอนผูก เพื่อยืนยันว่าปลายทางยินยอม แต่ไม่เก็บไว้)
-- (ข้อ 2 รหัสผ่าน RSA อยู่ในขั้น 0005 เพราะต้องแปลงเป็น aes_gcm ด้วยคำสั่ง ezcut-db passwords convert ก่อน)

ALTER TABLE betouts DROP COLUMN legacy_info;
ALTER TABLE credit_topups DROP COLUMN legacy_info;
ALTER TABLE dealers DROP COLUMN legacy_info;
ALTER TABLE round_fee_charges DROP COLUMN legacy_info;
ALTER TABLE round_reopens DROP COLUMN legacy_info;
ALTER TABLE round_results DROP COLUMN legacy_info;
ALTER TABLE rounds DROP COLUMN legacy_info;
ALTER TABLE tickets DROP COLUMN legacy_info;
ALTER TABLE transfers DROP COLUMN legacy_info;
ALTER TABLE rate_sets DROP COLUMN legacy_group;

-- ผูกบัญชีปลายทางจากรหัสที่เก็บไว้ ก่อนลบคอลัมน์ (เฉพาะบัญชีที่ยังไม่ถูกลบ)
UPDATE dealers d
JOIN users u ON u.owner_id = d.target_owner_id AND u.code = d.target_user_code AND u.deleted_at IS NULL
SET d.target_user_id = u.id
WHERE d.kind = 'in_system' AND d.target_user_id IS NULL AND d.target_user_code IS NOT NULL;

ALTER TABLE dealers
  DROP COLUMN target_user_code,
  DROP COLUMN target_password_enc,
  DROP COLUMN target_password_scheme;
