import { describe, expect, it } from 'vitest'
import type { Alert } from '@/api/types'
import { reticleGeoJSON } from './reticle'

const alert = (id: string): Alert => ({
  id,
  rule: 'A1',
  title: 'Rejeu',
  severity: 2,
  summary: '',
  zone: { minLat: 48, minLon: -4, maxLat: 48.2, maxLon: -3.6 },
  nodes: [],
  facts: [],
  firstSeen: '',
  lastSeen: '',
})

type F = {
  properties: { part: string; on: boolean }
  geometry: { type: string; coordinates: number[][] }
}

describe('reticleGeoJSON', () => {
  it('frames each zone: an area, 4 brackets, a broken crosshair, ticks and a ring', () => {
    const fc = reticleGeoJSON([alert('a')], null, null)
    const parts = (fc.features as F[]).map((f) => f.properties.part)
    const count = (p: string) => parts.filter((x) => x === p).length
    expect([count('area'), count('bracket'), count('cross'), count('tick'), count('ring')]).toEqual([1, 4, 4, 16, 1])
    // The top-left bracket sits on the corner and runs inward.
    const tl = (fc.features as F[]).find((f) => f.properties.part === 'bracket')!
    expect(tl.geometry.coordinates[1]).toEqual([-4, 48.2])
    // The crosshair runs past the frame.
    const xs = (fc.features as F[])
      .filter((f) => f.properties.part === 'cross')
      .flatMap((f) => f.geometry.coordinates.map((c) => c[0]!))
    expect(Math.min(...xs)).toBeLessThan(-4)
  })

  it('lights the hovered and the selected zone only', () => {
    const fc = reticleGeoJSON([alert('a'), alert('b'), alert('c')], 'a', 'b')
    const on = new Set(
      (fc.features as (F & { properties: { id: string } })[])
        .filter((f) => f.properties.on)
        .map((f) => f.properties.id),
    )
    expect([...on].sort()).toEqual(['a', 'b'])
  })
})

describe('alerts with several places', () => {
  it('frames each place with its own reticle', () => {
    const a = {
      ...alert('c'),
      zones: [{ minLat: 47, minLon: -2, maxLat: 47.1, maxLon: -1.9 }],
    }
    const fc = reticleGeoJSON([a], null, null)
    const rings = (fc.features as F[]).filter((f) => f.properties.part === 'ring')
    expect(rings).toHaveLength(2)
  })
})
