<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter, type LocationQueryRaw } from 'vue-router'
import Select from 'primevue/select'
import SelectButton from 'primevue/selectbutton'
import Button from 'primevue/button'
import ToggleButton from 'primevue/togglebutton'
import { useToast } from 'primevue/usetoast'
import EmptyState from '../components/EmptyState.vue'
import ListPage from '../components/ListPage.vue'
import ConnectHero from '../components/ConnectHero.vue'
import IssueRow from '../components/IssueRow.vue'
import DispatchDialog from '../components/DispatchDialog.vue'
import { useVirtualizer } from '@tanstack/vue-virtual'
import { rowHeight } from '../lib/appearance'
import { api } from '../api/client'
import type { Issue, IssueQuery, IssueRowData as Row, ItemKind } from '../api/types'
import PlatformIcon from '../components/PlatformIcon.vue'
import { canLocalResolve, isModPlatform, PLATFORMS, platformName } from '../lib/platforms'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '../stores/app'
import { typing } from '../lib/shortcuts'
import { useChunks } from '../lib/chunks'
import { rememberPosition, takePosition, type ListPosition } from '../lib/listMemory'

// Two pages over one list: Issues (issues + mod bug reports) and Comments (mod
// page comment threads); the preset fixes the kinds the list may show.
const props = withDefaults(defineProps<{ preset?: 'issues' | 'comments' }>(), { preset: 'issues' })
const PRESET_KINDS: Record<'issues' | 'comments', ItemKind[]> = { issues: ['issue', 'bug'], comments: ['comment'] }
const isComments = computed(() => props.preset === 'comments')
const presetKinds = computed(() => PRESET_KINDS[props.preset])

const app = useAppStore()
const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const toast = useToast()

// Infinite list: fixed row height (virtual scroller, no layout shift), chunks of
// CHUNK loaded while the viewport is within ~2 screens of the loaded end. Rows use
// native title tooltips: a tooltip directive per recycled row costs frames.
// Row height follows Settings → Appearance (density × text size).
const ROW = rowHeight
const CHUNK = 50
const SKELETON_ROWS = 6

// Filters live in the URL so a filtered view can be bookmarked and survives reloads.
const str = (v: unknown) => (typeof v === 'string' ? v : '')
const stateValues = computed(() => (isComments.value ? ['open', 'resolved', 'all'] : ['open', 'closed', 'resolved', 'all']))
const filters = computed(() => ({
  preset: props.preset,
  source: str(route.query.source),
  // A kind outside the page's preset is ignored (the comments page shows only comments).
  kind: presetKinds.value.length > 1 && (presetKinds.value as string[]).includes(str(route.query.kind)) ? (str(route.query.kind) as ItemKind) : ('' as const),
  repo: Number(str(route.query.repo)) || 0,
  // Comments page: open = waiting for an answer, resolved = «Решено»; Issues page: open / closed.
  state: (stateValues.value.includes(str(route.query.state)) ? str(route.query.state) : 'open') as 'open' | 'closed' | 'resolved' | 'all',
  label: str(route.query.label),
  q: str(route.query.q),
  unread: route.query.unread === '1',
}))
const query = (): IssueQuery => {
  const f = filters.value
  return { source: f.source, kind: f.kind, kinds: presetKinds.value, repo: f.repo, state: f.state, label: f.label, q: f.q, unread: f.unread }
}

function setQuery(patch: Partial<Record<'source' | 'kind' | 'repo' | 'state' | 'label' | 'q' | 'unread', string | number | boolean | null>>) {
  const q: LocationQueryRaw = { ...route.query }
  delete q.focus
  for (const [k, v] of Object.entries(patch)) {
    if (v === null || v === '' || v === false || v === 0) delete q[k]
    else q[k] = v === true ? '1' : String(v)
  }
  void router.replace({ query: q })
}

// Stale-while-revalidate per filter: a revisit (or a filter seen before) renders its last rows at once.
const list = useChunks<Issue>((cursor) => api.issues({ ...query(), cursor, limit: CHUNK }), { cacheKey: () => 'items:' + JSON.stringify(query()) })
const items = list.items
const total = list.total
const listError = list.error
const selected = ref<Issue[]>([])
const cursor = ref(-1)
/** Every label of this page's items (server), plus the ones seen in loaded rows meanwhile. */
const seenLabels = ref(new Set<string>())
async function loadLabels() {
  const r = await api.itemLabels(presetKinds.value)
  if (r.ok) seenLabels.value = new Set([...seenLabels.value, ...r.data])
}
const skeletons: Row[] = Array.from({ length: SKELETON_ROWS }, (_, i) => ({ id: -1 - i, skeleton: true }) as Row)
/** Loaded rows plus skeleton rows at the tail while the next chunk loads. */
const rows = computed<Row[]>(() => (list.loading.value || (!items.value.length && !list.done.value && !list.error.value) ? [...items.value, ...skeletons] : items.value))
const state = computed(() => (list.error.value ? (list.status.value === 404 ? 'unavailable' : 'error') : 'ok'))

watch(items, (v) => {
  for (const it of v) for (const l of it.labels) seenLabels.value.add(l)
})

// --- scrolling: TanStack virtualizer over a fixed row height; rows keyed by id
// keep their component while scrolling (only rows entering the view mount).
const scrollEl = ref<HTMLElement | null>(null)
const scroller = () => scrollEl.value
const virtualizer = useVirtualizer(
  computed(() => ({
    count: rows.value.length,
    getScrollElement: () => scrollEl.value,
    estimateSize: () => ROW.value,
    // (re-measured below when the row height setting changes)
    overscan: 10,
    getItemKey: (i: number) => rows.value[i]?.id ?? i,
  })),
)
watch(ROW, () => virtualizer.value.measure())
const virtualRows = computed(() => virtualizer.value.getVirtualItems())
const totalSize = computed(() => virtualizer.value.getTotalSize())
let firstVisible = 0
const newAbove = ref(0)
watch(virtualRows, (vr) => {
  if (!vr.length) return
  const el = scroller()
  firstVisible = el ? Math.floor(el.scrollTop / ROW.value) : vr[0].index
  const screen = el ? Math.ceil(el.clientHeight / ROW.value) : 12
  if (vr[vr.length - 1].index >= items.value.length - 2 * screen) void list.loadMore().then(checkNearEnd)
})
function checkNearEnd() {
  const el = scroller()
  if (!el || list.done.value || list.error.value) return
  const last = Math.floor((el.scrollTop + el.clientHeight) / ROW.value)
  const screen = Math.ceil(el.clientHeight / ROW.value)
  if (last >= items.value.length - 2 * screen) void list.loadMore().then(checkNearEnd)
}
function onScroll() {
  const el = scroller()
  if (el && el.scrollTop < ROW.value / 2) newAbove.value = 0
}
function toTop() {
  scroller()?.scrollTo({ top: 0, behavior: 'smooth' })
  newAbove.value = 0
}
/** Keeps the rows under the viewport in place after rows were added/removed above it. */
async function keepAnchor(deltaRows: number) {
  const el = scroller()
  if (!el || !deltaRows || el.scrollTop < ROW.value / 2) return
  const top = el.scrollTop
  await nextTick()
  el.scrollTop = Math.max(0, top + deltaRows * ROW.value)
}

function reload(restore?: ListPosition) {
  countsGen++
  list.reset()
  newAbove.value = 0
  cursor.value = -1
  lastToggled = -1
  selected.value = [] // bulk actions never reach rows the new filter hides
  scroller()?.scrollTo({ top: 0 })
  if (app.onboarding) return
  void list.loadMore().then(async () => {
    // Back from an item: the rows and the cursor where the reader left.
    if (restore) {
      const screens = Math.ceil((restore.top + (scroller()?.clientHeight ?? 0)) / ROW.value)
      while (items.value.length < Math.max(screens, restore.cursor + 1) && !list.done.value && !list.error.value) await list.loadMore()
      await nextTick()
      const el = scroller()
      if (el) el.scrollTop = restore.top
      if (restore.cursor < items.value.length) cursor.value = restore.cursor
    }
    checkNearEnd()
  })
}
const positionKey = () => 'items:' + JSON.stringify(query())
watch(filters, () => reload(), { deep: true })
watch(
  () => app.onboarding,
  () => reload(),
)

// --- live updates: new/moved rows at the head, changed rows patched in place,
// rows that left the filter removed; the scroll position stays put.
let refreshing = false
async function refreshLive() {
  if (app.onboarding || refreshing) return
  if (!items.value.length) {
    if (!list.loading.value) reload()
    return
  }
  refreshing = true
  try {
    const changes = app.lastChanges
    const prevTotal = list.total.value
    let added = 0
    let netAdded = 0
    let removed = 0
    let removedAbove = 0
    if (list.head.value) {
      const r = await api.issues({ ...query(), after: list.head.value, limit: 200 })
      if (r.ok && r.data.more) {
        reload() // too much changed: start over
        return
      }
      if (r.ok && r.data.items.length) {
        const ids = new Set(r.data.items.map((it) => it.id))
        const kept: Issue[] = []
        items.value.forEach((it, i) => {
          if (ids.has(it.id)) {
            if (i < firstVisible) removedAbove++
          } else kept.push(it)
        })
        netAdded = r.data.items.length - (items.value.length - kept.length)
        items.value = [...r.data.items, ...kept]
        list.head.value = r.data.headCursor
        added = r.data.items.length
      }
      if (r.ok && r.data.total !== undefined) list.total.value = r.data.total
    }
    // Re-check loaded rows: only the named items, or all of them when unknown.
    const named = changes?.map((c) => c.itemId).filter((id): id is number => !!id)
    const check = changes === null ? items.value.map((it) => it.id) : [...new Set(named)]
    for (let i = 0; i < check.length; i += 200) {
      const part = check.slice(i, i + 200)
      const r = await api.issues({ ...query(), ids: part })
      if (!r.ok) break
      const fresh = new Map(r.data.items.map((it) => [it.id, it]))
      const gone = new Set(part.filter((id) => !fresh.has(id)))
      if (!fresh.size && !gone.size) continue
      const next: Issue[] = []
      items.value.forEach((it, idx) => {
        if (gone.has(it.id)) {
          removed++
          if (idx < firstVisible + added) removedAbove++
          return
        }
        next.push(fresh.get(it.id) ?? it)
      })
      items.value = next
    }
    // An older item entered the filter without moving updated_at past head (e.g. [CLOSE] removed or reopened): reload.
    if (list.total.value !== null && (list.done.value ? items.value.length !== list.total.value : prevTotal !== null && list.total.value > prevTotal + netAdded - removed)) {
      reload()
      return
    }
    const byId = new Map(items.value.map((it) => [it.id, it]))
    selected.value = selected.value.filter((s) => byId.has(s.id)).map((s) => byId.get(s.id) as Issue)
    if (added && (scroller()?.scrollTop ?? 0) >= ROW.value / 2) newAbove.value += added
    await keepAnchor(added - removedAbove)
    await refreshCounts()
  } finally {
    refreshing = false
  }
}
watch(() => app.dataVersion, () => void refreshLive())

// --- filter controls
const search = ref(filters.value.q)
let searchTimer: number | undefined
watch(search, (v) => {
  window.clearTimeout(searchTimer)
  searchTimer = window.setTimeout(() => setQuery({ q: v.trim() }), 250)
})
watch(
  () => filters.value.q,
  (v) => {
    if (v !== search.value.trim()) search.value = v
  },
)

// Platforms with synced projects (or switched on) are offered; the rest stay listed, disabled.
const sourceOptions = computed(() => [
  { label: t('platforms.allPlatforms'), value: '', disabled: false },
  ...PLATFORMS.filter((p) => !isComments.value || isModPlatform(p)).map((p) => ({
    label: platformName(p),
    value: p as string,
    disabled: !app.repos.some((r) => r.platform === p) && !app.platforms.find((x) => x.id === p)?.enabled,
  })),
])
const kindOptions = computed(() => [
  { label: t('platforms.allKinds'), value: '' },
  ...presetKinds.value.map((k) => ({ label: t('platforms.kind.' + k), value: k })),
])
// One option per project as on the Projects page: a code project stands for its
// linked mod pages too (its items include theirs); a platform filter keeps the
// projects with a channel on that platform. A linked mod page picked elsewhere
// (old link) stays selectable so the field never renders empty.
const repoById = computed(() => new Map(app.repos.map((r) => [r.id, r])))
const repoOptions = computed(() => {
  const src = filters.value.source
  const heads = app.repos.filter((r) => !r.linkedTo || !repoById.value.has(r.linkedTo))
  const onSource = (r: (typeof heads)[number]) => !src || r.platform === src || !!r.links?.some((id) => repoById.value.get(id)?.platform === src)
  const opts = heads.filter(onSource).map((r) => ({ label: r.name, value: r.id, platform: r.platform }))
  const cur = repoById.value.get(filters.value.repo)
  if (cur && !opts.some((o) => o.value === cur.id)) opts.push({ label: cur.name, value: cur.id, platform: cur.platform })
  return [{ label: t('issues.allProjects'), value: 0, platform: '' }, ...opts]
})
const selectedRepo = computed(() => repoOptions.value.find((o) => o.value === filters.value.repo))
/** Keeps the project filter when it has a channel on the new platform. */
function setSource(v: string) {
  const r = repoById.value.get(filters.value.repo)
  const keep = !!r && (!v || r.platform === v || !!r.links?.some((id) => repoById.value.get(id)?.platform === v))
  setQuery({ source: v, repo: keep ? filters.value.repo : null })
}
const stateOptions = computed(() =>
  isComments.value
    ? [
        { label: t('comments.waitingFilter'), value: 'open' },
        { label: t('comments.resolvedFilter'), value: 'resolved' },
        { label: t('issues.all'), value: 'all' },
      ]
    : [
        { label: t('issues.open'), value: 'open' },
        { label: t('issues.closed'), value: 'closed' },
        { label: t('comments.resolvedFilter'), value: 'resolved' },
        { label: t('issues.all'), value: 'all' },
      ],
)
const labelOptions = computed(() => {
  const s = new Set(seenLabels.value)
  if (filters.value.label) s.add(filters.value.label)
  return [{ label: t('issues.anyLabel'), value: '' }, ...[...s].sort().map((l) => ({ label: l, value: l }))]
})
const anyFilter = computed(() => {
  const f = filters.value
  return !!(f.source || f.kind || f.repo || f.label || f.q || f.unread || f.state !== 'open')
})
function reset() {
  search.value = ''
  void router.replace({ query: {} })
}

/** Header counters from the server for the active filters (all but state / unread). */
const counts = computed(() => ({ resolved: 0, ...(list.counts.value ?? { open: 0, closed: 0, unread: 0 }) }))
let countsGen = 0
/** Re-reads the counters (a read or a sync changed them; the head refresh may not run). */
async function refreshCounts() {
  const gen = ++countsGen
  const key = positionKey()
  const r = await api.issues({ ...query(), limit: 1 })
  if (gen !== countsGen || key !== positionKey()) return
  if (r.ok && r.data.counts) list.counts.value = r.data.counts
}
/** Counter above that already shows the list size for the current state filter (the total is then not repeated). */
const stateCount = computed(() => {
  const c = counts.value
  if (filters.value.unread) return c.unread
  switch (filters.value.state) {
    case 'open':
      return c.open
    case 'closed':
      return c.closed
    case 'resolved':
      return c.resolved
    default:
      return c.open + c.closed
  }
})

function open(it: Row) {
  if (it.skeleton) return
  cursor.value = items.value.findIndex((x) => x.id === it.id) // back from the item lands on this row
  void router.push(`/item/${it.id}`)
}

// --- bulk actions: one request each; the toast counts the rows that really changed.
const busy = ref(false)
const resolvable = computed(() => selected.value.filter(canLocalResolve))
const allResolved = computed(() => resolvable.value.length > 0 && resolvable.value.every((s) => s.resolved))
async function bulk(action: 'read' | 'unread' | 'resolve' | 'reopen') {
  // Every selected row, not only the matching ones: a row's flags can lag the server, and a no-op is harmless.
  const ids = (action === 'resolve' || action === 'reopen' ? resolvable.value : selected.value).map((i) => i.id)
  if (!ids.length || busy.value) return
  busy.value = true
  const r = action === 'read' || action === 'unread' ? await api.setRead(ids, action === 'unread') : await api.setResolved(ids, action === 'resolve')
  busy.value = false
  if (!r.ok) {
    toast.add({ severity: 'error', summary: t('issues.bulkFailed'), detail: r.error, life: 5000 })
    return
  }
  // Show the new state at once; the refetch below (invalidate) confirms it or drops rows the filter hides.
  const sel = new Set(ids)
  if (action === 'read' || action === 'unread') {
    const unread = action === 'unread'
    items.value = items.value.map((it) => (sel.has(it.id) && it.unread !== unread && (!unread || it.state === 'open') ? { ...it, unread } : it))
  } else if (r.data.changed > 0) {
    const resolving = action === 'resolve'
    const drops = resolving
      ? filters.value.state === 'open' || filters.value.unread
      : filters.value.state === 'resolved' || (!isComments.value && filters.value.state === 'closed')
    if (drops) {
      const before = items.value.length
      items.value = items.value.filter((it) => !sel.has(it.id))
      if (list.total.value !== null) list.total.value = Math.max(0, list.total.value - (before - items.value.length))
    } else {
      items.value = items.value.map((it) =>
        sel.has(it.id) ? { ...it, resolved: resolving, state: resolving ? 'closed' : isComments.value ? it.state : 'open', ...(resolving ? { unread: false } : {}) } : it,
      )
    }
    list.save()
    void refreshCounts()
  }
  const doneKey = action === 'reopen' && !isComments.value ? 'reopenIssue' : action
  toast.add({ severity: 'success', summary: t('issues.bulkDone.' + doneKey, { n: r.data.changed }), life: 3000 })
  selected.value = []
  app.invalidate() // several rows changed: re-check every loaded row
}

const dispatchOpen = ref(false)

// --- keyboard: J/K move, Enter opens, X selects
const listPage = ref<InstanceType<typeof ListPage> | null>(null)
function focusSearch() {
  listPage.value?.focusSearch()
}
function ensureVisible(i: number) {
  virtualizer.value.scrollToIndex(i, { align: 'auto' })
}
// Physical keys (e.code): the shortcuts work on any keyboard layout (ЙЦУКЕН too).
function onKey(e: KeyboardEvent) {
  if (e.ctrlKey || e.metaKey || e.altKey || typing(e) || !items.value.length) return
  switch (e.code) {
    case 'KeyJ':
    case 'KeyK':
      e.preventDefault()
      cursor.value = Math.min(items.value.length - 1, Math.max(0, cursor.value + (e.code === 'KeyJ' ? 1 : -1)))
      ensureVisible(cursor.value)
      break
    case 'Enter':
    case 'NumpadEnter':
      if (cursor.value >= 0) open(items.value[cursor.value])
      break
    case 'KeyX':
      if (cursor.value >= 0) toggleAt(cursor.value, e.shiftKey)
      break
    case 'KeyU':
      e.preventDefault()
      void toggleRead()
      break
    case 'Escape':
      if (selected.value.length) selected.value = []
      break
  }
}
/** U: the selection (any unread → all read, else all unread), or the cursor row, flips read / unread. */
async function toggleRead() {
  if (selected.value.length) return bulk(selected.value.some((s) => s.unread) ? 'read' : 'unread')
  const it = items.value[cursor.value]
  if (!it || busy.value) return
  const unread = !it.unread
  busy.value = true
  const r = await api.setRead([it.id], unread)
  busy.value = false
  if (!r.ok) {
    toast.add({ severity: 'error', summary: t('issues.bulkFailed'), detail: r.error, life: 5000 })
    return
  }
  items.value = items.value.map((x) => (x.id === it.id ? { ...x, unread } : x))
  app.invalidate()
}
const selectedIds = computed(() => new Set(selected.value.map((s) => s.id)))
const cursorId = computed(() => items.value[cursor.value]?.id)
/** Row of the last checkbox toggle: Shift extends the selection from it. */
let lastToggled = -1
/** Toggles row i (the cursor follows); with range, every row from the last toggled one takes row i's new state. */
function toggleAt(i: number, range = false) {
  const it = items.value[i]
  if (!it) return
  const on = !selectedIds.value.has(it.id)
  const from = range && lastToggled >= 0 ? Math.min(lastToggled, i) : i
  const to = range && lastToggled >= 0 ? Math.max(lastToggled, i) : i
  const rows = items.value.slice(from, to + 1)
  const ids = new Set(rows.map((r) => r.id))
  selected.value = on ? [...selected.value.filter((s) => !ids.has(s.id)), ...rows] : selected.value.filter((s) => !ids.has(s.id))
  lastToggled = i
  cursor.value = i
}
function toggle(it: Row, range = false) {
  toggleAt(
    items.value.findIndex((x) => x.id === it.id),
    range,
  )
}
const allSelected = computed(() => items.value.length > 0 && items.value.every((it) => selectedIds.value.has(it.id)))
function toggleAll() {
  selected.value = allSelected.value ? [] : [...items.value]
}
onMounted(() => {
  reload(takePosition(positionKey()))
  void loadLabels()
  window.addEventListener('keydown', onKey)
  window.addEventListener('iw:focus-search', focusSearch)
  if (route.query.focus) focusSearch()
})
onBeforeUnmount(() => {
  window.clearTimeout(searchTimer)
  rememberPosition(positionKey(), { top: scroller()?.scrollTop ?? 0, cursor: cursor.value })
  window.removeEventListener('keydown', onKey)
  window.removeEventListener('iw:focus-search', focusSearch)
})
</script>

<template>
  <div
    class="page"
    :class="{ 'fill-page': !app.onboarding }"
  >
    <div
      v-if="!app.onboarding"
      class="page-head"
    >
      <div class="counters">
        <template v-if="isComments">
          <span class="counter"><span class="c-dot open" /> <b class="mono">{{ counts.open }}</b> {{ t('words.waiting', counts.open) }}</span>
          <span class="counter"><span class="c-dot closed" /> <b class="mono">{{ counts.closed - counts.resolved }}</b> {{ t('words.answered', counts.closed - counts.resolved) }}</span>
          <span class="counter"><i class="pi pi-check" /> <b class="mono">{{ counts.resolved }}</b> {{ t('words.resolved', counts.resolved) }}</span>
        </template>
        <template v-else>
          <span class="counter"><span class="c-dot open" /> <b class="mono">{{ counts.open }}</b> {{ t('words.open', counts.open) }}</span>
          <span class="counter"><span class="c-dot closed" /> <b class="mono">{{ counts.closed }}</b> {{ t('words.closed', counts.closed) }}</span>
          <span class="counter"><i class="pi pi-check" /> <b class="mono">{{ counts.resolved }}</b> {{ t('words.resolved', counts.resolved) }}</span>
        </template>
        <span class="counter"><span class="unread-dot" /> <b class="mono">{{ counts.unread }}</b> {{ t('words.unread', counts.unread) }}</span>
      </div>
    </div>

    <ConnectHero v-if="app.onboarding" />

    <template v-else>
      <ListPage
        ref="listPage"
        v-model:search="search"
        :search-placeholder="isComments ? t('comments.searchPlaceholder') : t('issues.searchPlaceholder')"
        :search-aria="isComments ? t('comments.searchAria') : t('issues.searchAria')"
        :resettable="anyFilter"
        :total="total !== stateCount ? total : null"
        :total-label="total === null ? '' : isComments ? t('words.commentItems', total) : t('words.issues', total)"
        @reset="reset"
      >
        <template #filters>
          <Select
            :model-value="filters.source"
            :options="sourceOptions"
            option-label="label"
            option-value="value"
            option-disabled="disabled"
            :aria-label="t('issues.source')"
            @update:model-value="setSource"
          >
            <template #value="{ value }">
              <span class="opt"><PlatformIcon
                v-if="value"
                :platform="value"
                :size="14"
              />{{ value ? platformName(value) : t('platforms.allPlatforms') }}</span>
            </template>
            <template #option="{ option }">
              <span class="opt"><PlatformIcon
                v-if="option.value"
                :platform="option.value"
                :size="14"
              />{{ option.label }}</span>
            </template>
          </Select>
          <Select
            v-if="!isComments"
            :model-value="filters.kind"
            :options="kindOptions"
            option-label="label"
            option-value="value"
            :aria-label="t('platforms.kindFilter')"
            @update:model-value="(v: string) => setQuery({ kind: v })"
          />
          <Select
            :model-value="filters.repo"
            :options="repoOptions"
            option-label="label"
            option-value="value"
            filter
            :aria-label="t('issues.project')"
            @update:model-value="(v: number) => setQuery({ repo: v })"
          >
            <template #value>
              <span
                v-if="selectedRepo"
                class="opt"
              ><PlatformIcon
                v-if="selectedRepo.platform"
                :platform="selectedRepo.platform"
                :size="14"
              />{{ selectedRepo.label }}</span>
              <span v-else>{{ t('issues.allProjects') }}</span>
            </template>
            <template #option="{ option }">
              <span class="opt"><PlatformIcon
                v-if="option.platform"
                :platform="option.platform"
                :size="14"
              />{{ option.label }}</span>
            </template>
          </Select>
          <Select
            v-if="!isComments"
            :model-value="filters.label"
            :options="labelOptions"
            option-label="label"
            option-value="value"
            filter
            :aria-label="t('issues.label')"
            @update:model-value="(v: string) => setQuery({ label: v })"
          />
          <SelectButton
            :model-value="filters.state"
            :options="stateOptions"
            option-label="label"
            option-value="value"
            :allow-empty="false"
            :aria-label="t('issues.state')"
            @update:model-value="(v: string) => setQuery({ state: v === 'open' ? '' : v })"
          />
          <ToggleButton
            v-tooltip.bottom="t('issues.onlyUnread')"
            :model-value="filters.unread"
            :on-label="t('issues.unread')"
            :off-label="t('issues.unread')"
            on-icon="pi pi-circle-fill"
            off-icon="pi pi-circle"
            :aria-label="t('issues.onlyUnread')"
            @update:model-value="(v: boolean) => setQuery({ unread: v })"
          />
        </template>

        <div class="panel table-panel">
          <button
            v-if="newAbove > 0"
            type="button"
            class="new-pill"
            @click="toTop"
          >
            <i class="pi pi-arrow-up" /> {{ t('issues.newAbove', newAbove) }}
          </button>
          <div
            class="vt"
            :class="{ 'no-labels': isComments }"
            role="grid"
            :aria-rowcount="total ?? undefined"
            :style="{ '--row': ROW + 'px' }"
          >
            <div
              class="vt-head"
              role="row"
            >
              <span class="c-sel"><input
                type="checkbox"
                :checked="allSelected"
                :indeterminate="selected.length > 0 && !allSelected"
                :disabled="!items.length"
                :aria-label="t('issues.selectAll')"
                @change="toggleAll"
              ></span>
              <span role="columnheader">{{ isComments ? t('comments.colItem') : t('issues.colIssue') }}</span>
              <span
                class="c-project"
                role="columnheader"
              >{{ t('issues.colProject') }}</span>
              <span
                v-if="!isComments"
                class="c-labels"
                role="columnheader"
              >{{ t('issues.colLabels') }}</span>
              <span
                class="c-num"
                role="columnheader"
              >{{ isComments ? t('comments.colReplies') : t('issues.colComments') }}</span>
              <span role="columnheader">{{ isComments ? t('comments.colLastReply') : t('issues.colUpdated') }}</span>
            </div>
            <div
              v-if="!rows.length"
              class="vt-empty"
            >
              <EmptyState
                v-if="state === 'unavailable'"
                icon="pi pi-server"
                :title="isComments ? t('comments.unavailable') : t('issues.unavailable')"
                :text="t('issues.unavailableText')"
              />
              <EmptyState
                v-else-if="state === 'error'"
                icon="pi pi-exclamation-triangle"
                :title="isComments ? t('comments.loadError') : t('issues.loadError')"
                :text="listError"
              >
                <Button
                  :label="t('common.retry')"
                  icon="pi pi-refresh"
                  size="small"
                  @click="reload()"
                />
              </EmptyState>
              <EmptyState
                v-else-if="anyFilter"
                icon="pi pi-filter"
                :title="t('issues.noMatch')"
                :text="t('issues.noMatchText')"
              >
                <Button
                  :label="t('issues.resetFilters')"
                  icon="pi pi-filter-slash"
                  size="small"
                  severity="secondary"
                  @click="reset"
                />
              </EmptyState>
              <EmptyState
                v-else
                :icon="isComments ? 'pi pi-comments' : 'pi pi-inbox'"
                :title="isComments ? t('comments.noOpen') : t('issues.noOpen')"
                :text="app.sync?.lastSync ? (isComments ? t('comments.nothingOpen') : t('issues.nothingOpen')) : t('issues.nothingSynced')"
              >
                <Button
                  v-if="!app.sync?.lastSync"
                  :label="t('common.syncNow')"
                  icon="pi pi-sync"
                  size="small"
                  :loading="app.syncing"
                  @click="app.syncNow()"
                />
              </EmptyState>
            </div>
            <div
              v-else
              ref="scrollEl"
              class="vt-body"
              @scroll.passive="onScroll"
            >
              <div
                class="vt-space"
                :style="{ height: totalSize + 'px' }"
              >
                <IssueRow
                  v-for="v in virtualRows"
                  :key="v.key as number"
                  :item="rows[v.index]"
                  :top="v.start"
                  :selected="selectedIds.has(rows[v.index].id)"
                  :active="cursorId === rows[v.index].id"
                  :hide-labels="isComments"
                  @toggle="(range: boolean) => toggle(rows[v.index], range)"
                  @open="open(rows[v.index])"
                />
              </div>
            </div>
          </div>
        </div>
      </ListPage>

      <Transition name="bulk">
        <div
          v-if="selected.length"
          class="bulk"
          role="toolbar"
          :aria-label="t('issues.bulkAria')"
        >
          <span class="bulk-count"><b class="mono">{{ selected.length }}</b> {{ t('words.selected', selected.length) }}</span>
          <Button
            :label="t('issues.sendToAgent')"
            icon="pi pi-sparkles"
            :severity="isComments && resolvable.length > 0 && !allResolved ? 'secondary' : undefined"
            @click="dispatchOpen = true"
          />
          <Button
            v-if="resolvable.length > 0"
            :label="allResolved ? (isComments ? t('comments.reopen') : t('item.reopen')) : t('comments.resolve')"
            :icon="allResolved ? 'pi pi-undo' : 'pi pi-check'"
            :severity="allResolved ? 'secondary' : isComments ? undefined : 'success'"
            :disabled="busy"
            @click="bulk(allResolved ? 'reopen' : 'resolve')"
          />
          <Button
            :label="t('issues.markRead')"
            icon="pi pi-eye"
            severity="secondary"
            :disabled="busy"
            @click="bulk('read')"
          />
          <Button
            :label="t('issues.markUnread')"
            icon="pi pi-eye-slash"
            severity="secondary"
            :disabled="busy"
            @click="bulk('unread')"
          />
          <Button
            v-tooltip.top="t('issues.clearTip')"
            icon="pi pi-times"
            severity="secondary"
            text
            rounded
            :aria-label="t('issues.clearAria')"
            @click="selected = []"
          />
        </div>
      </Transition>
      <DispatchDialog
        v-model:visible="dispatchOpen"
        :items="selected"
        @done="selected = []"
      />
    </template>
  </div>
</template>

<style scoped>
.counters {
  display: flex;
  gap: 18px;
  color: var(--iw-muted);
  font-size: calc(13px * var(--iw-fs, 1));
}

.counter {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.counter b {
  color: var(--iw-text);
  font-weight: 600;
}

.c-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
}

.c-dot.open {
  background: var(--iw-success);
}

.c-dot.closed {
  background: var(--iw-dimmed);
}

.opt {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}

.fill-page {
  width: 100%;
  flex: 1 1 0;
  min-height: 0;
  padding-bottom: 20px;
}

.fill-page :deep(.list-page) {
  flex: 1 1 0;
  min-height: 0;
}

.table-panel {
  position: relative;
  display: flex;
  flex-direction: column;
  flex: 1 1 0;
  min-height: 284px;
  overflow: hidden;
}

/* Virtual list: header + scroll body share one grid; every row is --row high. */
.vt {
  --cols: 2.25rem minmax(0, 1fr) 220px 190px 110px 120px;

  display: flex;
  flex-direction: column;
  flex: 1 1 0;
  min-height: 0;
}

.vt-head {
  flex: none;
  display: grid;
  grid-template-columns: var(--cols);
  align-items: center;
  column-gap: 12px;
  height: 44px;
  padding: 0 16px 0 12px;
  border-bottom: 1px solid var(--iw-border);
  font-size: calc(12px * var(--iw-fs, 1));
  font-weight: 500;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--iw-muted);
  background: var(--iw-surface);
}

.vt-head .c-sel {
  display: grid;
  place-items: center;
}

.vt-head input {
  width: 16px;
  height: 16px;
  accent-color: var(--iw-primary);
  cursor: pointer;
}

.vt-body {
  flex: 1 1 0;
  min-height: 240px;
  overflow-y: auto;
  overscroll-behavior: contain;
}

.vt-space {
  position: relative;
  width: 100%;
}

.new-pill {
  position: absolute;
  top: 52px;
  left: 50%;
  z-index: 5;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 6px 14px;
  transform: translateX(-50%);
  border: 0;
  border-radius: 999px;
  font: inherit;
  font-size: calc(13px * var(--iw-fs, 1));
  font-weight: 600;
  color: var(--iw-on-primary);
  background: var(--iw-primary);
  box-shadow: var(--iw-shadow);
  cursor: pointer;
}

.bulk {
  position: fixed;
  left: calc(50vw + var(--iw-side-offset, 0px) / 2);
  bottom: 24px;
  z-index: 30;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: center;
  gap: 8px 10px;
  width: max-content;
  max-width: calc(100vw - var(--iw-side-offset, 0px) - 32px);
  padding: 10px 12px 10px 18px;
  transform: translateX(-50%);
  border-radius: 14px;
  background: var(--iw-elevated);
  border: 1px solid var(--iw-border-strong);
  box-shadow: var(--iw-shadow);
  transition: left 180ms cubic-bezier(0.2, 0.8, 0.2, 1);
}

.bulk-count {
  margin-right: 6px;
  color: var(--iw-muted);
}

.bulk-count b {
  color: var(--iw-text);
}

.bulk-enter-active,
.bulk-leave-active {
  transition: opacity 160ms ease, transform 160ms ease;
}

.bulk-enter-from,
.bulk-leave-to {
  opacity: 0;
  transform: translate(-50%, 12px);
}

/* Comments page: no labels column (mod pages have no labels). */
.vt.no-labels {
  --cols: 2.25rem minmax(0, 1fr) 220px 110px 140px;
}

@media (width <= 1023px) {
  .vt,
  .vt.no-labels {
    --cols: 2.25rem minmax(0, 1fr) 200px 100px 110px;
  }

  .vt-head .c-labels {
    display: none;
  }
}

@media (width <= 767px) {
  .vt,
  .vt.no-labels {
    --cols: 2.25rem minmax(0, 1fr) 100px;
  }

  .vt-head .c-project,
  .vt-head .c-num {
    display: none;
  }
}</style>
