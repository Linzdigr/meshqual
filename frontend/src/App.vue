<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useMeshStore } from '@/stores/mesh'
import { useLiveStream } from '@/composables/useLiveStream'
import { useTheme } from '@/composables/useTheme'
import { api, ApiError } from '@/api/client'
import type { BBox, LinkKind } from '@/api/types'
import MeshMap from '@/components/MeshMap.vue'
import SnrLegend from '@/components/SnrLegend.vue'
import LinkPanel from '@/components/LinkPanel.vue'
import NodePanel from '@/components/NodePanel.vue'
import StatusBar from '@/components/StatusBar.vue'
import LayersControl from '@/components/LayersControl.vue'
import TraceControl from '@/components/TraceControl.vue'
import CompanionButton from '@/components/CompanionButton.vue'
import NodeSearch from '@/components/NodeSearch.vue'
import SitingControl from '@/components/SitingControl.vue'
import { useSitingStore } from '@/stores/siting'
import { sitesGeoJSON, type Proposal } from '@/siting/plan'
import type { NodeSearchHit, PacketTrace } from '@/api/types'
import PacketCard from '@/components/PacketCard.vue'
import WatchPanel from '@/components/WatchPanel.vue'
import { useWatchStore } from '@/stores/watch'
import { alertZones, reticleGeoJSON, SEVERITY_LABEL } from '@/map/reticle'
import type { Alert } from '@/api/types'
import { packetPath } from '@/map/packetPath'
import { useTraceStore } from '@/stores/trace'
import type { AltitudeRange } from '@/map/elevation'

const store = useMeshStore()
const trace = useTraceStore()
const siting = useSitingStore()
const { mode, dark, cycle } = useTheme()

const selectedRef = computed(() => store.selectedLinkId)

const mainEl = ref<HTMLElement | null>(null)
const legendEl = ref<HTMLElement | null>(null)
const panelEl = ref<HTMLElement | null>(null)
const meshMap = ref<InstanceType<typeof MeshMap> | null>(null)

/**
 * Shareable links. The URL carries the selection (?link=A:B or ?node=KEY) so
 * the address bar, and the share button that copies it, always point at what is
 * on screen. replaceState: selecting things should not pile up history entries.
 */
const initial = (() => {
  const p = new URLSearchParams(window.location.search)
  return { link: p.get('link'), node: p.get('node') }
})()
const deepLink = initial.link !== null || initial.node !== null

// A notice the map refresh does not clear (it resets store.error on success).
const notice = ref<string | null>(null)
let noticeTimer: number | undefined
/** A short confirmation that does not look like an error (unlike notice). */
const toast = ref<string | null>(null)
let toastTimer: number | undefined
function showToast(text: string) {
  toast.value = text
  window.clearTimeout(toastTimer)
  toastTimer = window.setTimeout(() => (toast.value = null), 2_500)
}

// C shows or hides the companions, unless the key is being typed somewhere.
function onKey(e: KeyboardEvent) {
  if (e.key !== 'c' && e.key !== 'C') return
  if (e.ctrlKey || e.metaKey || e.altKey) return
  const t = e.target as HTMLElement | null
  if (t && (t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName))) return
  store.showCompanions = !store.showCompanions
  showToast(store.showCompanions ? 'Compagnons affichés (C pour masquer)' : 'Compagnons masqués (C pour afficher)')
}
onMounted(() => window.addEventListener('keydown', onKey))
// The companion connected to the trace panel stays on the map: traces start there.
watch(
  () => trace.companion?.publicKey,
  (k) => (store.alwaysShown = k ? [k] : []),
)
onUnmounted(() => window.removeEventListener('keydown', onKey))

function showNotice(text: string) {
  notice.value = text
  window.clearTimeout(noticeTimer)
  noticeTimer = window.setTimeout(() => (notice.value = null), 12_000)
}

watch(
  () => [store.selectedLinkId, store.selectedNodeKey] as const,
  ([link, node]) => {
    if (link || node) notice.value = null
    const url = new URL(window.location.href)
    url.searchParams.delete('link')
    url.searchParams.delete('node')
    if (link) url.searchParams.set('link', link)
    else if (node) url.searchParams.set('node', node)
    window.history.replaceState(window.history.state, '', url)
  },
)

/**
 * Opens the selection from the URL. A node frames itself once its detail loads
 * (see the nodeDetail watcher). A link may lie outside the current map view, so
 * its ends are fetched and framed first; the next refresh then brings the link
 * itself, and its panel, into view.
 */
async function openDeepLink() {
  if (initial.node) {
    void store.selectNode(initial.node.toUpperCase())
    return
  }
  if (!initial.link) return
  const id = initial.link.toUpperCase()
  try {
    const d = await api.link(id)
    const points: [number, number][] = []
    for (const n of [d.a, d.b]) {
      if (n.Latitude !== null && n.Longitude !== null) points.push([n.Longitude, n.Latitude])
    }
    void store.selectLink(id)
    await nextTick()
    if (points.length > 0) meshMap.value?.focusPoints(points, focusPadding())
    lastFocusAt = Date.now()
  } catch {
    showNotice("Ce lien partagé n'a pas été entendu récemment : il n'est plus sur la carte.")
  }
}

// Narrow screens fold the legend under its mode switch. It folds again when a
// link or node is opened, so the panel docked at the bottom has the room.
const legendOpen = ref(false)

/** What the altitude colours currently span, for the scale beside the map controls. */
const altitudeRange = ref<AltitudeRange | null>(null)
watch(
  () => store.selectedLinkId ?? store.selectedNodeKey,
  (sel) => {
    if (sel) legendOpen.value = false
  },
)

/**
 * Map area hidden by the overlays, as fitBounds padding. On a narrow screen the
 * panel is docked at the bottom across the full width, so it pads the bottom.
 */
function focusPadding() {
  const gap = 32
  // Node labels hang below their point: leave them room at the top and bottom.
  const pad = { top: gap + 24, right: gap, bottom: gap + 24, left: gap }
  const m = mainEl.value?.getBoundingClientRect()
  if (!m) return pad
  const l = legendEl.value?.getBoundingClientRect()
  if (l && l.width > 0) {
    // Narrow screens put the legend across the top instead of down the left.
    if (l.width > m.width * 0.7) pad.top = l.bottom - m.top + gap
    else pad.left = l.right - m.left + gap
  }
  const r = panelEl.value?.getBoundingClientRect()
  if (r && r.width > 0) {
    if (r.width > m.width * 0.7) pad.bottom = m.bottom - r.top + gap
    else pad.right = m.right - r.left + gap
  } else if (store.selectedLinkId || store.selectedNodeKey) {
    // The panel is about to open (a shared link): keep its future place clear.
    if (m.width <= 760) pad.bottom = m.height * 0.52 + gap
    else pad.right = Math.min(460, m.width * 0.4) + gap
  }
  // The packet card: across the top, or docked at the bottom on a phone.
  const c = document.getElementById('packet-card')?.getBoundingClientRect()
  if (c && c.height > 0) {
    if (c.top - m.top < m.height / 2) pad.top = Math.max(pad.top, c.bottom - m.top + gap)
    else pad.bottom = Math.max(pad.bottom, m.bottom - c.top + gap)
  }
  return pad
}

// Frame the selected link once its panel is laid out, so the padding is real.
watch(
  () => store.selectedLinkId,
  async (id) => {
    if (!id) return
    lastFocusAt = Date.now()
    await nextTick()
    requestAnimationFrame(() => meshMap.value?.focus(id, focusPadding()))
  },
)

/**
 * The link panel settles its width after opening (it widens to fit node names,
 * and with a shared link it only appears once the link is loaded). Reframe when
 * that happens shortly after a selection, so the link is not left under it. A
 * later resize is the user's doing and leaves the view alone.
 */
let lastFocusAt = 0
const REFOCUS_WINDOW_MS = 4000
const panelObserver = new ResizeObserver(() => {
  const id = store.selectedLinkId
  if (!id || Date.now() - lastFocusAt > REFOCUS_WINDOW_MS) return
  meshMap.value?.focus(id, focusPadding())
})
watch(panelEl, (el, old) => {
  if (old) panelObserver.unobserve(old)
  if (el) panelObserver.observe(el)
})

// Frame a selected node with its neighbours once their positions are known.
watch(
  () => store.nodeDetail,
  async (d) => {
    if (!d) return
    const points: [number, number][] = []
    for (const n of [d.node, ...d.neighbors]) {
      if (n.lat !== null && n.lon !== null) points.push([n.lon, n.lat])
    }
    if (points.length === 0) return
    await nextTick()
    requestAnimationFrame(() => meshMap.value?.focusPoints(points, focusPadding()))
  },
)

/**
 * Refresh policy.
 *
 * The server pushes a coalesced `links:changed` over SSE; we debounce it into at
 * most one fetch per push interval. A plain 10s poll was the brief, but it is
 * both laggier and more wasteful than this: nothing is fetched while the mesh is
 * quiet, and a burst still costs one request. The interval timer below is only a
 * fallback for a dead stream.
 */
let debounce: number | undefined
let fallback: number | undefined
/** Links reported changed since the last fetch. */
const changedIds = new Set<string>()
/** Past this many, one full refresh is cheaper than a patch. */
const PATCH_MAX = 300

function scheduleRefresh(ids: string[] = []) {
  ids.forEach((id) => changedIds.add(id))
  if (debounce !== undefined) return
  debounce = window.setTimeout(() => {
    debounce = undefined
    const batch = [...changedIds]
    changedIds.clear()
    // Only the reported links: a few KB instead of the whole view.
    void (batch.length && batch.length <= PATCH_MAX ? store.patchLinks(batch) : store.refreshLinks())
  }, Math.max(400, store.pushIntervalMs / 2))
}

const stream = useLiveStream({
  linkId: selectedRef,
  onLinksChanged: (ids) => scheduleRefresh(ids),
  onFrame: (linkId, frame) => store.pushFrame(linkId, frame),
})

const counts = computed(() => {
  const out: Record<LinkKind, number> = { measured: 0, trace: 0, topology: 0 }
  for (const f of store.visibleLinks.features) out[f.properties.kind] = (out[f.properties.kind] ?? 0) + 1
  return out
})

/** While a trace path is being picked, a node click adds it to the path. */
function onSelectNode(key: string | null) {
  if (trace.selecting) {
    if (key) trace.pickNode(key)
    return
  }
  store.selectNode(key)
}

/** A node found by the search: selected (or added to a trace path) and framed with its neighbours. */
function onSearchHit(h: NodeSearchHit) {
  if (h.nodeType === 'companion' && !store.showCompanions) {
    store.showCompanions = true
    showToast('Compagnons affichés (C pour masquer)')
  }
  onSelectNode(h.key)
  // A trace pick loads no node detail, which frames a selection (see above): frame it here.
  if (trace.selecting) meshMap.value?.focusPoints([[h.lon, h.lat]], focusPadding())
}

// The siting panel takes the right side: a node or link panel would sit under it.
watch(
  () => siting.open,
  (on) => {
    if (!on) return
    store.selectLink(null)
    store.selectNode(null)
  },
)

// Proposed sites on the map, the selected one in front of the others.
watch(
  () => [siting.result, siting.selected] as const,
  ([r, sel]) => meshMap.value?.setSites(sitesGeoJSON(r, sel)),
)

/** Frames a proposed site with the nodes it would reach. */
function focusSite(p: Proposal) {
  const points: [number, number][] = [[p.lon, p.lat], ...p.links.map((l) => [l.lon, l.lat] as [number, number])]
  meshMap.value?.focusPoints(points, focusPadding())
}

// Picking a path wants the whole map: close any panel and its focus.
watch(
  () => trace.selecting,
  (on) => {
    if (!on) return
    store.selectLink(null)
    store.selectNode(null)
  },
)

// Trace readings label their links on the map while the panel is open: a
// returned trace, or in automatic mode the discovery and every trace back.
watch(
  () => [trace.labelHops, trace.open] as const,
  ([hops, open]) => meshMap.value?.setTraceLabels(open ? hops : []),
)

// The node panel's link hovered in its table or on the map: haloed on the
// map, highlighted in the table. Only the selected node's own links.
const hoveredLinkId = ref<string | null>(null)
function onMapHoverLinks(ids: string[]) {
  const mine = new Set(store.nodeDetail?.neighbors.map((n) => n.linkId) ?? [])
  hoveredLinkId.value = store.selectedNodeKey ? (ids.find((id) => mine.has(id)) ?? null) : null
}
watch(
  () => store.selectedNodeKey,
  () => (hoveredLinkId.value = null),
)
watch(hoveredLinkId, (id) => meshMap.value?.hoverLink(id))

// A packet's way, found by its hash in the search field (map/packetPath).
const packetHash = ref<string | null>(null)
const packetTrace = ref<PacketTrace | null>(null)
const packetLoading = ref(false)
const packetError = ref<string | null>(null)
const packetDrawn = computed(() => (packetTrace.value ? packetPath(packetTrace.value) : null))
let packetAc: AbortController | null = null

async function onPacket(hash: string) {
  packetAc?.abort()
  packetAc = new AbortController()
  store.selectLink(null)
  store.selectNode(null)
  packetHash.value = hash
  packetTrace.value = null
  packetError.value = null
  packetLoading.value = true
  try {
    packetTrace.value = await api.packet(hash, packetAc.signal)
    // Framed once the card shows its summary, so the padding is real.
    await nextTick()
    const points = packetDrawn.value?.points ?? []
    if (points.length) meshMap.value?.focusPoints(points, focusPadding())
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') return
    packetError.value =
      e instanceof ApiError && e.status === 404
        ? 'Aucune réception de ce paquet ces 7 derniers jours.'
        : 'Recherche impossible pour le moment.'
  } finally {
    packetLoading.value = false
  }
}

function closePacket() {
  packetAc?.abort()
  packetHash.value = null
  packetTrace.value = null
  packetError.value = null
  packetLoading.value = false
}

watch(packetDrawn, (p) => meshMap.value?.setPacketPath(p?.geojson ?? { type: 'FeatureCollection', features: [] }))

// ATTACK_MONITOR, typed in the search field: alert zones under a reticle, the
// rest of the map faded.
const monitor = useWatchStore()
function onCommand(cmd: string) {
  if (cmd !== 'ATTACK_MONITOR') return
  if (monitor.on) {
    monitor.stop()
    return
  }
  store.selectLink(null)
  store.selectNode(null)
  monitor.start()
}
watch(
  () => [monitor.on, monitor.alerts, monitor.selected, monitor.hovered?.id ?? null] as const,
  ([on, alerts, sel, hov]) => {
    // A selected alert has the map to itself: its reticle alone, its nodes ringed.
    const shown = sel ? alerts.filter((a) => a.id === sel) : alerts
    meshMap.value?.setAlerts(on ? reticleGeoJSON(shown, sel, hov) : { type: 'FeatureCollection', features: [] })
    meshMap.value?.setAlertNodes(on && sel ? (shown[0]?.nodes.map((n) => n.key) ?? []) : [])
  },
)
function frameAlert(a: Alert) {
  meshMap.value?.focusPoints(
    alertZones(a).flatMap((z) => [
      [z.minLon, z.minLat] as [number, number],
      [z.maxLon, z.maxLat] as [number, number],
    ]),
    focusPadding(),
  )
}
function onSelectAlert(id: string) {
  store.selectLink(null)
  store.selectNode(null)
  monitor.selected = id
}

// The traces, a packet's way or the monitor have the map to themselves: nodes
// and links they do not use fade like around a selected link.
watch(
  () =>
    packetDrawn.value?.routes ??
    (monitor.on
      ? monitor.selectedAlert
        ? [monitor.selectedAlert.nodes.map((n) => n.key)]
        : monitor.alerts.map((a) => a.nodes.map((n) => n.key))
      : null) ??
    trace.focusPaths,
  (routes) => meshMap.value?.setTraceFocus(routes),
)

// The trace tool goes with the companion: closed when it disconnects.
watch(
  () => trace.status,
  (s) => {
    if (s !== 'connected') trace.open = false
  },
)

function runCampaign() {
  void trace.runCampaign((hops) => meshMap.value?.animateHops(hops))
}

function runTrace() {
  void trace.run((hops) => meshMap.value?.animateHops(hops))
}

function onMoveEnd(b: BBox) {
  store.setBBox(b)
  void store.refreshLinks()
}

function onToggleKind(kind: LinkKind) {
  store.toggleKind(kind)
  void store.refreshLinks()
}

onMounted(async () => {
  await store.loadConfig()
  await Promise.all([store.refreshLinks(), store.refreshHealth()])
  await openDeepLink()

  // Health every 15s: it drives the source chips, not the map.
  let ticks = 0
  fallback = window.setInterval(() => {
    void store.refreshHealth()
    // If the stream is down, fall back to polling so the map does not go stale.
    // Otherwise a full refresh every minute: patches only bring the links the
    // stream named, so the others' ages, and the nodes, drift until then.
    if (!stream.connected.value || ++ticks % 4 === 0) void store.refreshLinks()
  }, 15_000)
})

onUnmounted(() => {
  if (debounce !== undefined) clearTimeout(debounce)
  if (fallback !== undefined) clearInterval(fallback)
  window.clearTimeout(noticeTimer)
  panelObserver.disconnect()
})

watch(
  () => store.selectedLinkId,
  (id) => {
    if (id) void store.loadFrames(id)
  },
)
</script>

<template>
  <div class="app">
    <StatusBar
      :meta="store.meta"
      :shown-links="store.visibleLinks.features.length"
      :health="store.health"
      :stream-connected="stream.connected.value"
      :loading="store.loading"
      :error="store.error ?? notice"
      :theme-mode="mode"
      @cycle-theme="cycle"
    >
      <NodeSearch @select="onSearchHit" @packet="onPacket" @command="onCommand" />
    </StatusBar>

    <main ref="mainEl">
      <MeshMap
        ref="meshMap"
        :links="store.visibleLinks"
        :nodes="store.visibleNodes"
        :selected-link-id="store.selectedLinkId"
        :selected-node-key="store.selectedNodeKey"
        :thresholds="store.snrThresholds"
        :dark="dark"
        :mode="store.viewMode"
        :asym-only="store.asymOnly"
        :asym-threshold="store.asymmetryThresholdDb"
        :busy="store.busyRule"
        :palette="store.palette"
        :issues="store.issues"
        :clock-max-sec="store.clock ? store.clockOffsetMaxSec : null"
        :altitude="store.altitude"
        :bridge="store.bridge"
        :no-auto-fit="deepLink"
        :trace-path="trace.campaignRunning ? trace.currentCampaignPath : trace.selecting || trace.running ? trace.path : []"
        :trace-start="trace.companion?.publicKey ?? null"
        @moveend="onMoveEnd"
        @select="(id) => !trace.selecting && store.selectLink(id)"
        @select-node="onSelectNode"
        @select-site="(id) => (siting.selected = id)"
        @hover-links="onMapHoverLinks"
        @hover-alert="(id, p) => monitor.on && (monitor.hovered = id ? { id, x: p.x, y: p.y } : null)"
        @select-alert="onSelectAlert"
        @altitude-range="(r) => (altitudeRange = r)"
      />

      <!-- The map's right-hand control column, under MapLibre's zoom buttons. -->
      <div class="map-tools">
        <TraceControl v-if="trace.status === 'connected'" @run="runTrace" @run-campaign="runCampaign" />
        <LayersControl
          :altitude="store.altitude"
          :range="altitudeRange"
          @toggle-altitude="store.altitude = !store.altitude"
          :bridge="store.bridge"
          :bridge-counts="store.bridgeCounts"
          :dark="dark"
          @toggle-bridge="store.bridge = !store.bridge"
        />
        <SitingControl @focus="focusSite" />
      </div>

      <PacketCard
        v-if="packetHash"
        :hash="packetHash"
        :trace="packetTrace"
        :path="packetDrawn"
        :loading="packetLoading"
        :error="packetError"
        @close="closePacket"
      />

      <CompanionButton :compact="!!(store.selectedLinkId || store.selectedNodeKey)" />

      <div ref="legendEl" class="overlay left">
        <SnrLegend
          :thresholds="store.snrThresholds"
          :kinds="store.kinds"
          :counts="counts"
          :mode="store.viewMode"
          :asym-only="store.asymOnly"
          :asym-count="store.asymmetricCount"
          :asym-threshold="store.asymmetryThresholdDb"
          :palette="store.palette"
          :functional-count="store.functionalCount"
          :busy-count="store.busyCount"
          :busy-min-hours="store.busyRule.minHours"
          :busy-min-samples="store.busyRule.minSamples"
          :retention-days="Math.round(store.measureRetentionSec / 86400)"
          :issue-counts="store.issueCounts"
          :listen-only-count="store.listenOnlyCount"
          :companion-count="store.companionCount"
          :show-companions="store.showCompanions"
          :issues="store.issues"
          :clock="store.clock"
          :clock-count="store.clockCount"
          :clock-max-sec="store.clockOffsetMaxSec"
          :active-hours="store.activeHours"
          @set-active-hours="(h) => (store.activeHours = h)"
          @toggle-clock="store.clock = !store.clock"
          @toggle-issue="store.toggleIssue"
          v-model:open="legendOpen"
          @toggle="onToggleKind"
          @set-mode="(m) => (store.viewMode = m)"
          @toggle-asym-only="store.asymOnly = !store.asymOnly"
          @set-palette="(p) => (store.palette = p)"
        />
      </div>

      <div v-if="store.selectedNodeKey" ref="panelEl" class="overlay right">
        <NodePanel
          :node-key="store.selectedNodeKey"
          :detail="store.nodeDetail"
          :thresholds="store.snrThresholds"
          :clock-max-sec="store.clockOffsetMaxSec"
          :active-sec="store.activeHours * 3600"
          :hovered-link-id="hoveredLinkId"
          @close="store.selectNode(null)"
          @open-link="(id) => store.selectLink(id)"
          @hover-link="(id) => (hoveredLinkId = id)"
        />
      </div>

      <div v-else-if="store.selectedLink" ref="panelEl" class="overlay right">
        <LinkPanel
          :link="store.selectedLink"
          :frames="store.frames"
          :history="store.history"
          :thresholds="store.snrThresholds"
          :asym-threshold="store.asymmetryThresholdDb"
          :retention-sec="store.measureRetentionSec"
          :profile="store.profile"
          @close="store.selectLink(null)"
          @profile-hover="(f) => meshMap?.markOnLink(store.selectedLinkId, f)"
          @set-antenna="store.setAntenna"
        />
      </div>
      <div v-else-if="monitor.on" ref="panelEl" class="overlay right">
        <WatchPanel
          @close="monitor.stop()"
          @frame="frameAlert"
          @node="(k) => store.selectNode(k)"
          @packet="onPacket"
        />
      </div>

      <div
        v-if="monitor.on && monitor.hoveredAlert && monitor.hovered && monitor.hovered.x >= 0"
        class="alert-tip"
        :style="{ left: `${monitor.hovered.x + 14}px`, top: `${monitor.hovered.y + 14}px` }"
        role="tooltip"
      >
        <span class="t">{{ monitor.hoveredAlert.title }}</span>
        <span class="sev" :class="`s${monitor.hoveredAlert.severity}`">{{
          SEVERITY_LABEL[monitor.hoveredAlert.severity]
        }}</span>
        <span class="s">{{ monitor.hoveredAlert.summary }}</span>
      </div>
      <p v-if="toast" class="toast" role="status">{{ toast }}</p>
    </main>
  </div>
</template>

<style scoped>
.app {
  display: flex;
  flex-direction: column;
  height: 100%;
}

main {
  position: relative;
  flex: 1;
  min-height: 0;
}

.alert-tip {
  position: absolute;
  z-index: 6;
  display: grid;
  grid-template-columns: 1fr auto;
  gap: 2px 10px;
  max-width: 260px;
  padding: 6px 10px;
  background: color-mix(in srgb, var(--surface-1) 96%, transparent);
  border: 1px solid var(--watch);
  border-radius: var(--radius);
  box-shadow: 0 3px 10px rgb(0 0 0 / 0.2);
  font-size: 12px;
  color: var(--text-primary);
  pointer-events: none;
}

.alert-tip .t {
  font-weight: 600;
}

.alert-tip .s {
  grid-column: 1 / -1;
  color: var(--text-secondary);
}

.alert-tip .sev {
  align-self: center;
  padding: 0 6px;
  font-size: 10.5px;
  border-radius: 8px;
  color: #fff;
}

.alert-tip .s1 {
  background: #6b7280;
}

.alert-tip .s2 {
  background: #d97706;
}

.alert-tip .s3 {
  background: #dc2626;
}

.toast {
  position: absolute;
  bottom: 40px;
  left: 50%;
  z-index: 4;
  transform: translateX(-50%);
  margin: 0;
  padding: 6px 12px;
  background: color-mix(in srgb, var(--surface-1) 94%, transparent);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: 0 2px 8px rgb(0 0 0 / 0.15);
  font-size: 12px;
  color: var(--text-primary);
  pointer-events: none;
}

.map-tools {
  position: absolute;
  top: 78px;
  right: 10px;
  z-index: 3;
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 8px;
}

.overlay {
  position: absolute;
  top: 12px;
  z-index: 2;
  max-height: calc(100% - 24px);
  pointer-events: auto;
}

.left {
  left: 12px;
}

.right {
  right: 56px;
  display: flex;
}

@media (max-width: 760px) {
  .overlay {
    top: auto;
    bottom: 12px;
    left: 12px;
    right: 12px;
    max-height: 52%;
  }

  .right {
    right: 12px;
  }

  /* The legend stays up top, beside the zoom buttons; the panel docks below. */
  .left {
    top: 12px;
    bottom: auto;
    right: 56px;
    max-height: 45%;
  }
}
</style>
