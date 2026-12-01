// Package ids สร้าง id แบบ snowflake (ไม่ใช้ AUTO_INCREMENT แยกเว็บไปอยู่คนละ MySQL ภายหลังได้โดย id ไม่ชน)
//
//	| ms ตั้งแต่ 2026-01-01 เวลาไทย (41 bit) | node (10 bit) | ลำดับใน ms เดียวกัน (12 bit) |
//
// ใช้ได้ถึงราวปี 2095 ข้อมูลที่ย้ายมาจากระบบเดิมใช้ id เดิม (ต่ำกว่า 2^31) จึงไม่ชนกัน
// id เกิน 2^53 API ต้องส่งเป็น string เสมอ
package ids

import (
	"errors"
	"sync"
	"time"
)

const (
	nodeBits = 10
	seqBits  = 12
	maxNode  = 1<<nodeBits - 1
	maxSeq   = 1<<seqBits - 1
)

// Epoch จุดเริ่มนับเวลา
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("ICT", 7*3600))

// Generator สร้าง id ไม่ซ้ำภายใน node เดียว ใช้พร้อมกันหลาย goroutine ได้
type Generator struct {
	mu   sync.Mutex
	node uint64
	last int64
	seq  uint64
	now  func() time.Time
}

// New สร้าง Generator ของ node (0-1023) แต่ละ process ที่เขียน DB เดียวกันต้องใช้ node ไม่ซ้ำกัน
func New(node int) (*Generator, error) {
	if node < 0 || node > maxNode {
		return nil, errors.New("node ต้องอยู่ระหว่าง 0 ถึง 1023")
	}
	return &Generator{node: uint64(node), now: time.Now}, nil
}

// Next id ถัดไป
func (g *Generator) Next() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := g.now().Sub(Epoch).Milliseconds()
	if ms < g.last {
		// นาฬิกาถอยหลัง (ปรับเวลาเครื่อง): ใช้ ms เดิมต่อ ไม่ออก id ซ้ำ
		ms = g.last
	}
	if ms == g.last {
		g.seq++
		if g.seq > maxSeq {
			// เกิน 4096 id ใน ms เดียว: ยืมเวลาถัดไป
			ms++
			g.seq = 0
		}
	} else {
		g.seq = 0
	}
	g.last = ms
	return uint64(ms)<<(nodeBits+seqBits) | g.node<<seqBits | g.seq
}

// Time เวลาที่ id ถูกสร้าง (สำหรับ id ที่ Generator สร้าง)
func Time(id uint64) time.Time {
	return Epoch.Add(time.Duration(id>>(nodeBits+seqBits)) * time.Millisecond)
}
