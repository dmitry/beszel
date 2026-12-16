import { expect, test } from "bun:test"
import { getChartRecordType } from "./chart-record-type"

const minute = 60_000
const hour = 60 * minute
const day = 24 * hour
const s = (ms: number) => ms / 1000
const defaults = {
	"1m": s(hour),
	"10m": s(12 * hour),
	"20m": s(day),
	"120m": s(7 * day),
	"480m": s(30 * day),
	"24h": s(5 * 365 * day),
}

// chart ranges with their own record type and length, as in chartTimeData
const ranges = {
	"1h": { type: "1m", expectedInterval: minute, length: hour },
	"12h": { type: "10m", expectedInterval: 10 * minute, length: 12 * hour },
	"24h": { type: "20m", expectedInterval: 20 * minute, length: day },
	"1w": { type: "120m", expectedInterval: 120 * minute, length: 7 * day },
	"30d": { type: "480m", expectedInterval: 480 * minute, length: 30 * day },
	"1y": { type: "24h", expectedInterval: day, length: 365 * day, maxPoints: 400 },
	"5y": { type: "24h", expectedInterval: day, length: 5 * 365 * day, maxPoints: 2000 },
} as const

function typeFor(name: keyof typeof ranges, retention: Record<string, number>, endAgo = 0) {
	const range = ranges[name]
	const end = new Date(Date.now() - endAgo)
	return getChartRecordType(range, new Date(end.getTime() - range.length), end, retention).type
}

test("default retention keeps each range's own record type", () => {
	for (const name of Object.keys(ranges) as (keyof typeof ranges)[]) {
		expect(typeFor(name, defaults)).toBe(ranges[name].type)
	}
})

test("hubs without retention info use the range's own record type", () => {
	expect(typeFor("12h", {})).toBe("10m")
})

test("longer retention gives finer records without loading too many points", () => {
	const retention = { ...defaults, "1m": s(7 * day) }
	expect(typeFor("12h", retention)).toBe("1m")
	expect(typeFor("24h", retention)).toBe("1m")
	// a week of 1m records is more than a chart loads
	expect(typeFor("1w", retention)).toBe("120m")
})

test("earlier periods use the finest records still kept for them", () => {
	expect(typeFor("1h", { ...defaults, "1m": s(7 * day) }, 3 * day)).toBe("1m")
	expect(typeFor("1h", defaults, 3 * day)).toBe("120m")
})
