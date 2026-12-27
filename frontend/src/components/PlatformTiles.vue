<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import PlatformIcon from './PlatformIcon.vue'
import { useAppStore } from '../stores/app'
import { platformName } from '../lib/platforms'

// Overview: compact platform connection/health strip with quick links (totals live in KPI cards and Top projects).
const app = useAppStore()
const { t } = useI18n()

const tiles = computed(() =>
  (['nexus', 'curseforge', 'factorio', 'steam'] as const).map((id) => {
    const repos = app.repos.filter((r) => r.platform === id)
    const st = app.platforms.find((p) => p.id === id)
    const state = st?.state ?? 'disabled'
    const on = !!st?.enabled || repos.length > 0
    const readOnly = state === 'connected' && st?.session === 'none'
    const bad = on && ['relogin', 'error', 'signed_out'].includes(state)
    const tone = !on ? 'off' : bad ? 'bad' : readOnly ? 'warn' : state === 'connected' ? 'ok' : 'idle'
    return {
      id,
      name: platformName(id),
      projects: repos.length,
      state,
      readOnly,
      on,
      bad,
      tone,
    }
  }),
)
</script>

<template>
  <div class="platforms">
    <RouterLink
      v-for="p in tiles"
      :key="p.id"
      :to="p.on && !p.bad ? { name: 'comments', query: { source: p.id } } : '/connections'"
      class="p-tile panel"
      :class="{ off: !p.on }"
    >
      <PlatformIcon
        :platform="p.id"
        :size="30"
        tile
      />
      <div class="t-main">
        <div class="t-name">
          {{ p.name }}
        </div>
        <div class="t-sub">
          <span
            class="t-state"
            :class="p.tone"
          ><span class="t-dot" />{{ !p.on ? t('platforms.setUp') : p.readOnly ? t('platforms.readOnlyShort') : t('platforms.state.' + p.state) }}</span>
          <template v-if="p.on">
            <span class="t-sep">·</span>
            <span class="t-count"><b class="mono">{{ p.projects }}</b> {{ t('platforms.projects', p.projects) }}</span>
          </template>
          <template v-else>
            <span class="t-sep">·</span>
            <span class="t-count">{{ t('platforms.off') }}</span>
          </template>
        </div>
      </div>
      <i
        class="pi pi-angle-right t-arrow"
        aria-hidden="true"
      />
    </RouterLink>
  </div>
</template>

<style scoped>
/* Four compact tiles: one row when wide, 2 × 2 below. */
.platforms {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
}

.p-tile {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 12px 14px;
  color: var(--iw-text);
  cursor: pointer;
  transition: border-color 150ms ease, background 150ms ease;
}

.p-tile:hover {
  border-color: var(--iw-border-strong);
  background: var(--iw-hover);
  color: var(--iw-text);
}

.p-tile.off {
  opacity: 0.78;
}

.t-main {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.t-name {
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.t-sub {
  display: flex;
  align-items: center;
  gap: 5px;
  min-width: 0;
  font-size: calc(12px * var(--iw-fs, 1));
  color: var(--iw-muted);
}

.t-sep {
  color: var(--iw-dimmed);
  flex: none;
}

.t-count {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.t-sub b {
  color: var(--iw-text);
}

.t-state {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  font-size: calc(11.5px * var(--iw-fs, 1));
  color: var(--iw-muted);
  white-space: nowrap;
}

.t-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--iw-dimmed);
  flex: none;
}

.t-state.ok {
  color: var(--iw-success);
}

.t-state.ok .t-dot {
  background: var(--iw-success);
}

.t-state.warn {
  color: var(--iw-warn);
}

.t-state.warn .t-dot {
  background: var(--iw-warn);
}

.t-state.bad {
  color: var(--iw-danger);
}

.t-state.bad .t-dot {
  background: var(--iw-danger);
}

.t-arrow {
  flex: none;
  font-size: calc(13px * var(--iw-fs, 1));
  color: var(--iw-dimmed);
  transition: color 150ms ease;
}

.p-tile:hover .t-arrow {
  color: var(--iw-text);
}

@media (width <= 1439px) {
  .platforms {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (width <= 699px) {
  .platforms {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
