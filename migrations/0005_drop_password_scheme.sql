-- 0005 เลิกใช้รหัสผ่าน RSA ของระบบเดิม (ผู้ใช้สั่ง 29 พ.ย. 2569)
--
-- รหัสผ่านยังเข้ารหัสแบบถอดกลับได้ (เจ้าของและ master ต้องดูรหัสผ่านได้ ตัดสินใจข้อ 2)
-- หลังขั้นนี้ password_enc เป็น AES-256-GCM อย่างเดียว รูปแบบ base64(key id 1 ไบต์ | nonce 12 ไบต์ | ciphertext+tag)
-- key อยู่ใน env EZCUT_DB_PASSWORD_KEY ไม่อยู่ใน DB
--
-- เงื่อนไข: ต้องไม่เหลือแถว password_scheme = 'rsa' (ตัวรันเช็กให้ก่อน) แปลงด้วย
--   ezcut-db passwords convert -rsa-key <ไฟล์ private key ของระบบเดิม> -apply

ALTER TABLE users DROP COLUMN password_scheme;
ALTER TABLE masters DROP COLUMN password_scheme;
