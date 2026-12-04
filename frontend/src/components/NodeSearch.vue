<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { api } from '@/api/client'
import type { NodeSearchHit } from '@/api/types'

const emit = defineEmits<{ select: [NodeSearchHit]; packet: [string]; command: [string] }>()

/** Hidden commands: offered only once typed in full. */
const COMMANDS: Record<string, string> = { ATTACK_MONITOR: 'Surveillance des attaques' }

const typeLabel: Record<string, string> = {
  repeater: 'Répéteur',
  companion: 'Compagnon',
  room: 'Room server',
  sensor: 'Capteur',
  none: 'Inconnu',
}

const input = ref<HTMLInputElement | null>(null)
const query = ref('')
const hits = ref<NodeSearchHit[]>([])
const active = ref(0)
const open = ref(false)
const searching = ref(false)
/** The query the shown hits answer, so "aucun nœud" does not flash while typing. */
const answered = ref('')

/** The server searches every node: the map only loads those in view. */
const MIN_CHARS = 2
const DEBOUNCE_MS = 180
let timer: number | undefined
let ac: AbortController | null = null

watch(query, (q) => {
  window.clearTimeout(timer)
  ac?.abort()
  if (packetHash.value || command.value) {
    open.value = true
    active.value = 0
  }
  const t = q.trim()
  if (t.length < MIN_CHARS) {
    hits.value = []
    answered.value = ''
    searching.value = false
    return
  }
  searching.value = true
  timer = window.setTimeout(async () => {
    ac = new AbortController()
    try {
      const r = await api.searchNodes(t, ac.signal)
      hits.value = r.nodes
      answered.value = t
      active.value = 0
      open.value = true
    } catch {
      // Aborted by the next keystroke, or the server is away: keep what is shown.
    } finally {
      searching.value = false
    }
  }, DEBOUNCE_MS)
})

/** A packet hash in full (16 hex digits, spaces or colons allowed): offered before the nodes. */
const packetHash = computed(() => {
  const h = query.value.replace(/[\s:]/g, '')
  return /^[0-9a-f]{16}$/i.test(h) ? h.toUpperCase() : null
})
const command = computed(() => {
  const c = query.value.trim().toUpperCase()
  return c in COMMANDS ? c : null
})
/** A row before the nodes: a hidden command, or a packet hash. */
const lead = computed(() => !!(command.value || packetHash.value))
/** Rows of the list: the lead row, then the nodes. */
const rows = computed(() => (lead.value ? 1 : 0) + hits.value.length)

const empty = computed(
  () => open.value && !searching.value && !lead.value && answered.value !== '' && hits.value.length === 0,
)

function done() {
  open.value = false
  query.value = ''
  input.value?.blur()
}

function choose(i: number) {
  if (lead.value) {
    if (i === 0) {
      if (command.value) emit('command', command.value)
      else emit('packet', packetHash.value!)
      return done()
    }
    i--
  }
  const h = hits.value[i]
  if (!h) return
  emit('select', h)
  done()
}

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    if (!rows.value) return
    e.preventDefault()
    open.value = true
    const n = rows.value
    active.value = (active.value + (e.key === 'ArrowDown' ? 1 : n - 1)) % n
  } else if (e.key === 'Enter') {
    e.preventDefault()
    choose(active.value)
  } else if (e.key === 'Escape') {
    if (query.value) query.value = ''
    else input.value?.blur()
    open.value = false
  }
}

// "/" jumps to the field, unless a key is being typed somewhere.
function onGlobalKey(e: KeyboardEvent) {
  if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return
  const t = e.target as HTMLElement | null
  if (t && (t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName))) return
  e.preventDefault()
  input.value?.focus()
}
onMounted(() => window.addEventListener('keydown', onGlobalKey))
onUnmounted(() => {
  window.removeEventListener('keydown', onGlobalKey)
  window.clearTimeout(timer)
  ac?.abort()
})
</script>

<template>
  <div class="search">
    <i class="pi" :class="searching ? 'pi-spin pi-spinner' : 'pi-search'" aria-hidden="true" />
    <input
      ref="input"
      v-model="query"
      type="search"
      placeholder="Rechercher un nœud ou un paquet"
      aria-label="Rechercher un nœud par nom ou clé, ou un paquet par son hash"
      title="Nom, début de clé publique, ou hash de paquet en entier (16 caractères hexadécimaux). Raccourci : /"
      autocomplete="off"
      spellcheck="false"
      role="combobox"
      aria-controls="node-search-list"
      :aria-expanded="open && rows > 0"
      :aria-activedescendant="open && rows ? `node-hit-${active}` : undefined"
      @keydown="onKeydown"
      @focus="open = rows > 0"
      @blur="open = false"
    />
    <ul v-if="open && rows" id="node-search-list" class="list" role="listbox">
      <li
        v-if="lead"
        id="node-hit-0"
        role="option"
        :aria-selected="active === 0"
        :class="{ active: active === 0, command: !!command }"
        @mousedown.prevent="choose(0)"
        @mousemove="active = 0"
      >
        <template v-if="command">
          <span class="name mono">{{ command }}</span>
          <span class="meta">{{ COMMANDS[command] }}</span>
        </template>
        <template v-else>
          <span class="name">Chemin du paquet</span>
          <span class="meta mono">{{ packetHash }}</span>
        </template>
      </li>
      <li
        v-for="(h, j) in hits"
        :id="`node-hit-${j + (lead ? 1 : 0)}`"
        :key="h.key"
        role="option"
        :aria-selected="j + (lead ? 1 : 0) === active"
        :class="{ active: j + (lead ? 1 : 0) === active }"
        @mousedown.prevent="choose(j + (lead ? 1 : 0))"
        @mousemove="active = j + (lead ? 1 : 0)"
      >
        <span class="name">{{ h.name || h.key.slice(0, 8) }}</span>
        <span class="meta">
          {{ typeLabel[h.nodeType] ?? h.nodeType }}<template v-if="h.listenOnly"> · écoute seule</template
          ><template v-if="h.regionName"> · {{ h.regionName }}</template>
          · <span class="mono">{{ h.key.slice(0, 4) }}</span>
        </span>
      </li>
    </ul>
    <p v-else-if="empty" class="list none" role="status">Aucun nœud sur la carte pour « {{ answered }} »</p>
  </div>
</template>

<style scoped>
.search {
  position: relative;
  display: flex;
  align-items: center;
  flex: 0 1 240px;
  min-width: 140px;
}

@media (max-width: 760px) {
  .search {
    flex: 1 1 auto;
    min-width: 0;
  }
}

.search > .pi {
  position: absolute;
  left: 8px;
  font-size: 10.5px;
  color: var(--text-muted);
  pointer-events: none;
}

input {
  width: 100%;
  padding: 4px 8px 4px 25px;
  background: var(--surface-0);
  border: 1px solid var(--border);
  border-radius: 10px;
  color: var(--text-primary);
  font: inherit;
  font-size: 11.5px;
}

input:focus {
  outline: none;
  border-color: var(--accent);
}

.list {
  position: absolute;
  top: calc(100% + 4px);
  left: 0;
  z-index: 20;
  width: max(100%, 280px);
  margin: 0;
  padding: 4px;
  list-style: none;
  background: var(--surface-1);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: 0 6px 20px rgb(0 0 0 / 0.18);
}

li {
  display: flex;
  flex-direction: column;
  gap: 1px;
  padding: 5px 8px;
  border-radius: 4px;
  cursor: pointer;
}

li.active {
  background: var(--surface-2);
}

.name {
  font-size: 12px;
  font-weight: 500;
  color: var(--text-primary);
  overflow-wrap: anywhere;
}

.meta {
  font-size: 10.5px;
  color: var(--text-secondary);
}

.mono {
  font-family: var(--mono);
}

li.command .name {
  color: var(--watch);
}

.none {
  padding: 8px 10px;
  font-size: 11px;
  color: var(--text-secondary);
}
</style>
