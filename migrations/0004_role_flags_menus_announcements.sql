-- 0004 role ในเมนูและประกาศเป็นตัวอักษรเดียวแบบเดียวกับ users.role (ผู้ใช้สั่ง 29 พ.ย. 2569)
--
--   O = เจ้าของ   A = พนักงาน   M = สมาชิก   S = สมาชิกย่อย
--
-- menus.for_role        ตัวอักษรเดียว A / M / S
-- announcements.show_to ตัวอักษรเรียงตามลำดับ O A M S ไม่ซ้ำ อย่างน้อย 1 ตัว เช่น "OAMS" = ทุกคน, "MS" = สมาชิกและสมาชิกย่อย

ALTER TABLE menus MODIFY for_role ENUM('staff','member','sub_member','A','M','S') NOT NULL;
UPDATE menus SET for_role = CASE for_role WHEN 'staff' THEN 'A' WHEN 'member' THEN 'M' WHEN 'sub_member' THEN 'S' ELSE for_role END;
ALTER TABLE menus MODIFY for_role CHAR(1) CHARACTER SET ascii COLLATE ascii_bin NOT NULL;
ALTER TABLE menus ADD CONSTRAINT ck_menus_for_role CHECK (for_role IN ('A','M','S'));

ALTER TABLE announcements ADD COLUMN show_to_flags VARCHAR(4) CHARACTER SET ascii COLLATE ascii_bin NULL AFTER show_to;
UPDATE announcements SET show_to_flags = CONCAT(
  IF(FIND_IN_SET('owner', show_to), 'O', ''), IF(FIND_IN_SET('staff', show_to), 'A', ''),
  IF(FIND_IN_SET('member', show_to), 'M', ''), IF(FIND_IN_SET('sub_member', show_to), 'S', ''));
ALTER TABLE announcements DROP COLUMN show_to;
ALTER TABLE announcements RENAME COLUMN show_to_flags TO show_to;
ALTER TABLE announcements MODIFY show_to VARCHAR(4) CHARACTER SET ascii COLLATE ascii_bin NOT NULL;
ALTER TABLE announcements ADD CONSTRAINT ck_announcements_show_to CHECK (show_to <> '' AND REGEXP_LIKE(show_to, '^O?A?M?S?$', 'c'));
