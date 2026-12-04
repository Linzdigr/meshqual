<script setup lang="ts">
import { computed } from 'vue'
import type { Alert } from '@/api/types'
import { alertZones, SEVERITY_LABEL } from '@/map/reticle'
import { useWatchStore } from '@/stores/watch'
import { useMeshStore } from '@/stores/mesh'
import { formatDuration, secondsSince } from '@/utils/duration'

const emit = defineEmits<{
  close: []
  frame: [Alert]
  node: [string]
  packet: [string]
}>()

const watch = useWatchStore()
const mesh = useMeshStore()

/** Alerts whose zone touches the map view, then the others. */
const split = computed(() => {
  const b = mesh.bbox
  const inView = (a: Alert) =>
    !!b &&
    alertZones(a).some(
      (z) => z.maxLat >= b.minLat && z.minLat <= b.maxLat && z.maxLon >= b.minLng && z.minLon <= b.maxLng,
    )
  return {
    here: watch.alerts.filter(inView),
    elsewhere: watch.alerts.filter((a) => !inView(a)),
  }
})

const rules = computed(() => watch.data?.rules ?? [])
const ruleWhat = computed(() => {
  const r = rules.value.find((x) => x.id === watch.selectedAlert?.rule)
  return r?.what ?? ''
})
const ago = (at?: string) => (at ? formatDuration(secondsSince(at)) : '—')
const clock = (at: string) =>
  new Date(at).toLocaleString('fr-FR', {
    day: '2-digit',
    month: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })

function open(a: Alert) {
  watch.selected = a.id
  emit('frame', a)
}
</script>

<template>
  <aside class="panel" aria-label="ATTACK_MONITOR">
    <header>
      <h2 class="mono">ATTACK_MONITOR</h2>
      <button type="button" class="x" aria-label="Quitter" title="Quitter" @click="emit('close')">✕</button>
    </header>

    <p v-if="watch.error" class="muted">{{ watch.error }}</p>
    <p v-else-if="!watch.data" class="muted"><i class="pi pi-spin pi-spinner" aria-hidden="true" /> Analyse…</p>
    <p v-else-if="!watch.data.enabled" class="muted">Base de données requise.</p>

    <!-- Detail -->
    <template v-else-if="watch.selectedAlert">
      <button type="button" class="back" @click="watch.selected = null">‹ Alertes</button>
      <div class="title">
        <span class="rule mono">{{ watch.selectedAlert.rule }}</span>
        <h3>{{ watch.selectedAlert.title }}</h3>
        <span class="sev" :class="`s${watch.selectedAlert.severity}`">{{
          SEVERITY_LABEL[watch.selectedAlert.severity]
        }}</span>
      </div>
      <p class="what">{{ ruleWhat }}</p>
      <p class="when mono">
        depuis {{ clock(watch.selectedAlert.firstSeen) }} · vu il y a
        {{ ago(watch.selectedAlert.lastSeen) }}
      </p>

      <dl class="facts">
        <template v-for="f in watch.selectedAlert.facts" :key="f.label">
          <dt>{{ f.label }}</dt>
          <dd class="mono">{{ f.value }}</dd>
        </template>
      </dl>

      <h4>Nœuds</h4>
      <ul class="nodes">
        <li v-for="n in watch.selectedAlert.nodes" :key="n.key + n.role">
          <button type="button" @click="emit('node', n.key)">
            {{ n.name || n.key.slice(0, 8) }}
          </button>
          <span class="role">{{ n.role }}</span>
        </li>
      </ul>

      <template v-if="watch.selectedAlert.packets?.length">
        <h4>Paquets</h4>
        <ul class="packets">
          <li v-for="p in watch.selectedAlert.packets" :key="p">
            <button type="button" class="mono" title="Chemin du paquet" @click="emit('packet', p)">
              {{ p }}
            </button>
          </li>
        </ul>
      </template>

      <div class="actions">
        <button type="button" class="frame" @click="emit('frame', watch.selectedAlert)">Cadrer</button>
      </div>
      <p class="note">Anomalie, pas une preuve.</p>
    </template>

    <!-- List -->
    <template v-else>
      <p class="muted mono">
        {{ watch.alerts.length }} alerte{{ watch.alerts.length > 1 ? 's' : '' }}
        · éval. il y a
        {{ ago(watch.data.evaluatedAt) }}
      </p>
      <template v-if="watch.alerts.length">
        <section
          v-for="g in [
            { key: 'here', label: 'Dans la vue', list: split.here },
            { key: 'elsewhere', label: 'Ailleurs', list: split.elsewhere },
          ]"
          :key="g.key"
          class="group"
        >
          <h4>
            {{ g.label }} <span class="mono n">{{ g.list.length }}</span>
          </h4>
          <ul v-if="g.list.length" class="alerts">
            <li v-for="a in g.list" :key="a.id">
              <button
                type="button"
                :class="{ hovered: watch.hovered?.id === a.id }"
                @click="open(a)"
                @mouseenter="watch.hovered = { id: a.id, x: -1, y: -1 }"
                @mouseleave="watch.hovered = null"
              >
                <span class="dot" :class="`s${a.severity}`" :title="SEVERITY_LABEL[a.severity]" />
                <span class="body">
                  <span class="t">{{ a.title }}</span>
                  <span class="s">{{ a.summary }}</span>
                </span>
                <span class="age mono">{{ ago(a.lastSeen) }}</span>
              </button>
            </li>
          </ul>
          <p v-else class="empty">—</p>
        </section>
      </template>
      <p v-else class="calm">Aucune alerte.</p>
      <p v-if="watch.data.error" class="muted">Règles en échec : {{ watch.data.error }}</p>

      <details class="catalog">
        <summary>Règles ({{ rules.length }})</summary>
        <dl>
          <template v-for="r in rules" :key="r.id">
            <dt>
              <span class="mono">{{ r.id }}</span> {{ r.title }}
            </dt>
            <dd>{{ r.what }}</dd>
          </template>
        </dl>
      </details>
    </template>
  </aside>
</template>

<style scoped>
.panel {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 340px;
  max-height: 100%;
  overflow-y: auto;
  padding: 12px 14px 14px;
  background: color-mix(in srgb, var(--surface-1) 97%, transparent);
  border: 1px solid var(--border);
  border-top: 3px solid var(--watch);
  border-radius: var(--radius);
  box-shadow: 0 4px 14px rgb(0 0 0 / 0.14);
  font-size: 12px;
  color: var(--text-primary);
}

@media (max-width: 760px) {
  .panel {
    width: auto;
  }
}

header {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

h2 {
  margin: 0;
  font-size: 13px;
  letter-spacing: 0.08em;
  color: var(--watch);
}

.x,
.back {
  background: none;
  border: none;
  color: var(--text-secondary);
  cursor: pointer;
  font: inherit;
}

.back {
  align-self: flex-start;
  padding: 0;
}

.mono {
  font-family: var(--mono);
  font-variant-numeric: tabular-nums;
}

.muted,
.note,
.when,
.what {
  margin: 0;
  color: var(--text-secondary);
}

.note {
  margin-top: 4px;
  font-size: 10.5px;
  color: var(--text-muted);
}

.calm {
  margin: 4px 0;
  color: var(--text-secondary);
}

.title {
  display: flex;
  align-items: center;
  gap: 8px;
}

.title h3 {
  margin: 0;
  font-size: 14px;
}

.rule {
  padding: 1px 5px;
  font-size: 10.5px;
  color: var(--watch);
  border: 1px solid var(--watch);
  border-radius: 3px;
}

.sev {
  margin-left: auto;
  padding: 1px 7px;
  font-size: 10.5px;
  border-radius: 9px;
  color: #fff;
}

.s1 {
  background: #6b7280;
}

.s2 {
  background: #d97706;
}

.s3 {
  background: #dc2626;
}

.facts {
  display: grid;
  grid-template-columns: auto 1fr;
  gap: 3px 12px;
  margin: 4px 0;
  padding: 8px 10px;
  background: var(--surface-2);
  border-radius: var(--radius);
}

.facts dt {
  color: var(--text-secondary);
}

.facts dd {
  margin: 0;
  text-align: right;
  overflow-wrap: anywhere;
}

h4 {
  margin: 6px 0 0;
  font-size: 10.5px;
  font-weight: 600;
  letter-spacing: 0.05em;
  text-transform: uppercase;
  color: var(--text-secondary);
}

ul {
  margin: 0;
  padding: 0;
  list-style: none;
}

.nodes li,
.packets li {
  display: flex;
  align-items: baseline;
  gap: 8px;
  padding: 2px 0;
}

.nodes button,
.packets button {
  padding: 0;
  background: none;
  border: none;
  color: var(--accent);
  font: inherit;
  cursor: pointer;
  text-align: left;
}

.role {
  color: var(--text-muted);
  font-size: 11px;
}

.actions {
  margin-top: 6px;
}

.frame {
  padding: 4px 12px;
  background: none;
  border: 1px solid var(--watch);
  border-radius: var(--radius);
  color: var(--watch);
  font: inherit;
  cursor: pointer;
}

.alerts li button {
  display: grid;
  grid-template-columns: 10px 1fr auto;
  align-items: start;
  gap: 8px;
  width: 100%;
  padding: 6px 4px;
  background: none;
  border: none;
  border-bottom: 1px solid var(--border);
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}

.alerts li button:hover,
.alerts li button.hovered {
  background: var(--surface-2);
}

.dot {
  width: 9px;
  height: 9px;
  margin-top: 3px;
  border-radius: 50%;
}

.body {
  display: flex;
  flex-direction: column;
  gap: 1px;
}

.t {
  font-weight: 600;
}

.s,
.age {
  font-size: 11px;
  color: var(--text-secondary);
}

.group h4 {
  display: flex;
  align-items: baseline;
  gap: 6px;
  margin: 8px 0 2px;
}

.group .n {
  font-weight: 400;
  color: var(--text-muted);
}

.empty {
  margin: 2px 0 4px;
  color: var(--text-muted);
}

.catalog {
  margin-top: 6px;
  color: var(--text-secondary);
}

.catalog summary {
  cursor: pointer;
}

.catalog dl {
  display: grid;
  grid-template-columns: 1fr;
  gap: 1px;
  margin: 6px 0 0;
}

.catalog dt {
  margin-top: 4px;
  color: var(--text-primary);
}

.catalog dd {
  margin: 0;
  font-size: 11px;
}
</style>
