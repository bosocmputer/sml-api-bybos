# SML image release

ผู้ใช้ขอให้จัดทำ image release เพื่อใช้งานร่วมกับ Nexflow โดยคงการตั้งค่าปัจจุบันและฐานข้อมูล SML รวมถึง `ploy_test` ไม่เปลี่ยนหรือเผยแพร่ข้อมูลลับ สร้าง candidate image ที่ระบุ commit และ digest ผ่าน CI และตรวจความเป็น private ก่อนใช้งานจริง ไม่ deploy หรือเปลี่ยน SML production โดยอัตโนมัติ
