-- เปลี่ยนรหัสเว็บ (owners.code) ที่ชนกับชื่อหน้าของระบบใหม่ — ผู้ใช้สั่ง 1 ธ.ค. 2569 ให้เปลี่ยนรหัสเว็บของรายที่ชน
--
-- ทำไม: ลิงก์ล็อกอินคือ /{owner_code} ถ้ารหัสเว็บตรงกับโฟลเดอร์ของหน้าเว็บ (login, fix_login, member, admin, master, _next, 404 ...)
-- IIS จะเปิดหน้านั้นแทนหน้าล็อกอิน สมาชิกของเว็บนี้เข้าระบบไม่ได้ (รายชื่อเต็มอยู่ใน internal/ownercode)
-- ตรวจใน ezcut_db ของเครื่องเมื่อ 1 ธ.ค.: ชน 1 ราย และยังใช้งานอยู่
--
-- รันเองทีละขั้น (เครื่องทดสอบก่อน แล้วค่อย production) ก่อนรันขั้น 2:
--   - ตกลงรหัสใหม่กับเจ้ามือรายนั้น และเตรียมแจ้งลิงก์ใหม่ /{รหัสใหม่} ให้สมาชิกของเว็บนั้น (ลิงก์เดิมจะใช้ไม่ได้)
--   - รหัสใหม่ต้องไม่ซ้ำเจ้าของอื่นที่ยังไม่ถูกลบ (มี UNIQUE uq_owners_active_code กันไว้อยู่แล้ว)

-- 1) ดูว่าชนกี่ราย (ไม่แสดงรหัส) ควรได้ 1
SELECT COUNT(*) AS collisions, SUM(is_active) AS active
FROM owners
WHERE deleted_at IS NULL
  AND (LOWER(code) IN ('404','index','login','fix_login','member','admin','master','ws','auth','healthz')
       OR code LIKE '\_%' OR code REGEXP '[./\\?#%&:]');

-- 2) แก้ 2 บรรทัดนี้แล้วรันทั้งชุด
SET @old_code = '<รหัสเดิมที่ชน>';
SET @new_code = '<รหัสใหม่>';

START TRANSACTION;
UPDATE owners
SET code = @new_code, updated_at = NOW(3)
WHERE deleted_at IS NULL
  AND code = @old_code
  AND (LOWER(code) IN ('404','index','login','fix_login','member','admin','master','ws','auth','healthz')
       OR code LIKE '\_%' OR code REGEXP '[./\\?#%&:]');
-- ต้องได้ 1 ถ้าไม่ใช่ให้ ROLLBACK; แทน COMMIT;
SELECT ROW_COUNT() AS updated;
COMMIT;

-- 3) ตรวจซ้ำ ควรได้ 0
SELECT COUNT(*) AS collisions
FROM owners
WHERE deleted_at IS NULL
  AND (LOWER(code) IN ('404','index','login','fix_login','member','admin','master','ws','auth','healthz')
       OR code LIKE '\_%' OR code REGEXP '[./\\?#%&:]');
