import { defineStore } from "pinia";
import { computed, ref, shallowRef } from "vue";
import { api } from "@/api/client";
import type { AlertsResponse } from "@/api/types";

/** How often the alerts are fetched while the monitor is on (relayd evaluates every 3 min). */
const POLL_MS = 60_000;

/** ATTACK_MONITOR: the attack monitor mode, turned on from the search field. */
export const useWatchStore = defineStore("watch", () => {
  const on = ref(false);
  const data = shallowRef<AlertsResponse | null>(null);
  const error = ref<string | null>(null);
  const selected = ref<string | null>(null);
  /** The zone under the pointer and where, for the tooltip. */
  const hovered = ref<{ id: string; x: number; y: number } | null>(null);

  const alerts = computed(() => data.value?.alerts ?? []);
  const selectedAlert = computed(
    () => alerts.value.find((a) => a.id === selected.value) ?? null,
  );
  const hoveredAlert = computed(
    () => alerts.value.find((a) => a.id === hovered.value?.id) ?? null,
  );

  let timer: number | undefined;
  let ac: AbortController | null = null;

  async function refresh() {
    ac?.abort();
    ac = new AbortController();
    try {
      data.value = await api.alerts(ac.signal);
      error.value = null;
      if (selected.value && !alerts.value.some((a) => a.id === selected.value))
        selected.value = null;
    } catch (e) {
      if (e instanceof DOMException && e.name === "AbortError") return;
      error.value = "Alertes indisponibles.";
    }
  }

  function start() {
    if (on.value) return;
    on.value = true;
    void refresh();
    timer = window.setInterval(refresh, POLL_MS);
  }

  function stop() {
    on.value = false;
    window.clearInterval(timer);
    ac?.abort();
    data.value = null;
    selected.value = null;
    hovered.value = null;
  }

  return {
    on,
    data,
    error,
    selected,
    hovered,
    alerts,
    selectedAlert,
    hoveredAlert,
    start,
    stop,
    refresh,
  };
});
