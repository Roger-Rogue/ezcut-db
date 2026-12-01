-- 0003 role ของผู้ใช้เก็บเป็นตัวอักษรเดียว (ผู้ใช้สั่ง 29 พ.ย. 2569)
--
--   O = เจ้าของ (owner)   A = พนักงาน (staff)   M = สมาชิก (member)   S = สมาชิกย่อย (sub_member)
--
-- ตัวอักษรตรงกับรหัสผู้ใช้ของระบบเดิม (A001, M001, S00101) ใน API ยังเป็น Role enum เหมือนเดิม (แปลงที่ internal/roles)
-- CHECK แทนการตรวจค่าที่ ENUM เคยทำ: รับได้แค่ O/A/M/S ตัวพิมพ์ใหญ่

-- CHECK เดิมอ้างค่า 'sub_member' ต้องเอาออกก่อนแปลง ไม่งั้นแถวสมาชิกย่อยผิดเงื่อนไขระหว่างทาง
ALTER TABLE users DROP CHECK ck_users_parent;
ALTER TABLE users MODIFY role ENUM('owner','staff','member','sub_member','O','A','M','S') NOT NULL;
UPDATE users SET role = CASE role
  WHEN 'owner' THEN 'O' WHEN 'staff' THEN 'A' WHEN 'member' THEN 'M' WHEN 'sub_member' THEN 'S' ELSE role END;
ALTER TABLE users MODIFY role CHAR(1) CHARACTER SET ascii COLLATE ascii_bin NOT NULL;
ALTER TABLE users
  ADD CONSTRAINT ck_users_role CHECK (role IN ('O','A','M','S')),
  ADD CONSTRAINT ck_users_parent CHECK ((role = 'S') = (parent_id IS NOT NULL));
