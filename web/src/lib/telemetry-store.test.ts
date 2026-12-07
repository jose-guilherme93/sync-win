import { get } from 'svelte/store'
import { afterEach, describe, expect, it } from 'vitest'
import { addTelemetryPoint, deviceHistoryStore, resetTelemetry } from './telemetry-store'

describe('telemetry history store', () => {
  afterEach(resetTelemetry)

  it('uses collection time and does not duplicate a sample during faster UI polling', () => {
    const hardware = {
      collected_at: '2026-10-07T12:00:00Z',
      cpu_usage_percent: 42,
      memory_used_bytes: 25,
      memory_total_bytes: 100
    }

    addTelemetryPoint('device-1', hardware)
    addTelemetryPoint('device-1', hardware)

    const points = get(deviceHistoryStore('device-1'))
    expect(points).toHaveLength(1)
    expect(points[0]).toMatchObject({ timestamp: hardware.collected_at, cpu: 42, memory: 25 })
  })

  it('keeps a measured zero instead of turning it into a gap', () => {
    // An idle disk reports 0 B/s. Dropping it made the live chart show a hole
    // where the history windows plot a flat zero line.
    addTelemetryPoint('device-zero', {
      collected_at: '2026-10-07T12:00:00Z',
      cpu_usage_percent: 1,
      memory_used_bytes: 1,
      memory_total_bytes: 100,
      disk_read_rate: 0,
      disk_write_rate: 0,
      power_watts: 0
    })

    const points = get(deviceHistoryStore('device-zero'))
    expect(points).toHaveLength(1)
    expect(points[0]).toMatchObject({ diskRead: 0, diskWrite: 0, power: 0 })
  })

  it('still leaves a field the agent did not report undefined', () => {
    addTelemetryPoint('device-missing', {
      collected_at: '2026-10-07T12:00:00Z',
      cpu_usage_percent: 1,
      memory_used_bytes: 1,
      memory_total_bytes: 100
    })

    const points = get(deviceHistoryStore('device-missing'))
    expect(points[0].diskRead).toBeUndefined()
    expect(points[0].power).toBeUndefined()
  })
})
