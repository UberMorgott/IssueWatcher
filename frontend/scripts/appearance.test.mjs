// node --test scripts/: muted/dimmed tokens must meet WCAG AA (>= 4.5:1) on
// both base surface and elevated surface, including borderline custom colours.
import assert from 'node:assert/strict'
import { test } from 'node:test'
import { contrast, tokens } from '../src/lib/appearance.ts'

const PALETTES = [
  {
    id: 'indigo',
    dark: { accent: '#86a5ff', background: '#0b1017', surface: '#121a24', text: '#ecf2f8' },
    light: { accent: '#365fd3', background: '#f5f7fa', surface: '#ffffff', text: '#172331' },
  },
  {
    id: 'ocean',
    dark: { accent: '#46c8cc', background: '#071316', surface: '#0e1d21', text: '#e4f3f4' },
    light: { accent: '#0b7479', background: '#f1f7f7', surface: '#ffffff', text: '#0f2a2e' },
  },
  {
    id: 'forest',
    dark: { accent: '#62cf8c', background: '#0a110c', surface: '#111b14', text: '#e8f2ea' },
    light: { accent: '#1d7443', background: '#f3f7f3', surface: '#ffffff', text: '#15251a' },
  },
  {
    id: 'amber',
    dark: { accent: '#f2b45c', background: '#13100a', surface: '#1c1810', text: '#f5eee2' },
    light: { accent: '#94570b', background: '#faf6ef', surface: '#ffffff', text: '#291f12' },
  },
  {
    id: 'rose',
    dark: { accent: '#f27fa9', background: '#140b10', surface: '#1e1318', text: '#f6e9ef' },
    light: { accent: '#b12d5c', background: '#fbf4f7', surface: '#ffffff', text: '#2a161f' },
  },
  {
    id: 'graphite',
    dark: { accent: '#b8bec9', background: '#0d0e10', surface: '#16171a', text: '#ececee' },
    light: { accent: '#3d424b', background: '#f5f5f6', surface: '#ffffff', text: '#1a1b1e' },
  },
]

function assertAA(label, colors, mode) {
  const tk = tokens(colors, mode)
  for (const fgKey of ['--iw-muted', '--iw-dimmed']) {
    for (const bgKey of ['--iw-surface', '--iw-elevated']) {
      const ratio = contrast(tk[fgKey], tk[bgKey])
      assert.ok(ratio >= 4.5, `${label} ${mode}: ${fgKey} (${tk[fgKey]}) on ${bgKey} (${tk[bgKey]}) = ${ratio.toFixed(2)} < 4.5`)
    }
  }
}

test('borderline #767676 on #ffffff achieves WCAG AA on both surface and elevated', () => {
  assertAA('borderline-light', { accent: '#365fd3', background: '#f5f7fa', surface: '#ffffff', text: '#767676' }, 'light')
})

test('borderline #767676 on #000000 achieves WCAG AA on both surface and elevated', () => {
  assertAA('borderline-dark', { accent: '#86a5ff', background: '#000000', surface: '#000000', text: '#767676' }, 'dark')
})

test('all built-in dark and light palettes achieve WCAG AA on both surface and elevated', () => {
  for (const p of PALETTES) {
    assertAA(p.id, p.dark, 'dark')
    assertAA(p.id, p.light, 'light')
  }
})
