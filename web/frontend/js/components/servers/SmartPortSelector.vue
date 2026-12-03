<template>
    <div>
      <n-form-item :label="trans('labels.server_port')" :path="serverPortPath">
        <n-input-number
            name="server_port"
            id="server_port"
            :min="MIN_PORT"
            :max="MAX_PORT"
            v-model:value="serverPort"
        />
        <template #feedback>
          <span v-if="serverPortWarning" class="help-block"><strong>{{ serverPortWarning }}</strong></span>
          <span v-else-if="poolExhausted && serverPort == null" class="help-block">
            <strong>{{ trans('dedicated_servers.port_range_exhausted') }}</strong>
          </span>
        </template>
      </n-form-item>

      <n-form-item :label="trans('labels.query_port')" :path="queryPortPath">
        <n-input-number
            name="query_port"
            type="number"
            id="server_port"
            :min="MIN_PORT"
            :max="MAX_PORT"
            v-model:value="queryPort"
        />
      </n-form-item>

      <n-form-item :label="trans('labels.rcon_port')" :path="rconPortPath">
        <n-input-number
            name="rcon_port"
            type="number"
            id="server_port"
            :min="MIN_PORT"
            :max="MAX_PORT"
            v-model:value="rconPort"
        />
      </n-form-item>
    </div>
</template>

<script setup>
import { ref, computed, watch, onMounted, defineModel } from 'vue';
import { storeToRefs } from 'pinia'
import { useNodeStore } from '@/store/node'
import { useGameStore } from '@/store/game'
import { useGameListStore } from '@/store/gameList'
import { useGameModStore } from '@/store/gameMod'
import { useServerStore } from '@/store/server'
import {
  NFormItem,
  NInputNumber
} from 'naive-ui';
import { trans } from '@/i18n/i18n';
import { PORT_RANGE_KEY, findFreePort, inPortRange, parsePortRange } from '@/parts/portRange';

const MIN_PORT = 1024;
const MAX_PORT = 65535;

// An unspecified address overlaps every other one, as the API sees it.
const WILDCARD_IPS = ['0.0.0.0', '::'];

// Fallbacks for games whose metadata does not set default_port / query_port_offset /
// rcon_port_offset. The game mod metadata overrides the game metadata.
const DEFAULT_PORTS = {
  'ark': 7777,
  'arma2': 2302,
  'arma2ao': 2302,
  'arma3': 2302,
  'cod4': 28960,
  'fivem': 30120,
  'hurtworld': 12871,
  'hytale': 5520,
  'justcause': 7777,
  'minecraft': 25565,
  'mta': 22003,
  'rok': 7350,
  'rust': 28015,
  'samp': 7777,
  'teamspeak3': 9987,
  'quake': 26000,
  'q1': 26000,
  'quake2': 27910,
  'q2': 27910,
  'quake3': 27960,
  'q3': 27960,
  'quake4': 28004,
  'q4': 28004,
  'default': 27015,
};

const PORT_DIFF = {
  'arma2': [0, 0],
  'arma2ao': [0, 0],
  'arma3': [0, 0],
  'cod4': [0, 0],
  'mta': [0, 2],
  'samp': [0, 0],
  'hurtworld': [10, 0],
  'justcause': [0, 0],
  'fivem': [0, 0],
  'ark': [0, 0],
  'rust': [2, 1],
  'minecraft': [0, 1],
  'rok': [0, 0],
  'teamspeak3': [24, 35],
  'default': [0, 0],
};

const props = defineProps({
  initialServerIp: String,
  initialServerPort: Number,
  initialQueryPort: Number,
  initialRconPort: Number,
  game: String,
  serverPortPath: { type: String, default: 'serverPort' },
  rconPortPath: { type: String, default: 'rconPort' },
  queryPortPath: { type: String, default: 'queryPort' },
});

const emit = defineEmits(['update:serverPort', 'update:rconPort', 'update:queryPort']);

const nodeStore = useNodeStore()
const gameStore = useGameStore()
const serverStore = useServerStore()
const gameListStore = useGameListStore()
const gameModStore = useGameModStore()
const { nodeId: dsId, busyPorts, node } = storeToRefs(nodeStore)
const { gameCode } = storeToRefs(gameStore)
const { games } = storeToRefs(gameListStore)
const { mod: selectedMod, modId: selectedModId } = storeToRefs(gameModStore)
const { formIp: selectedIp } = storeToRefs(serverStore)

const serverPort = defineModel('serverPort')
const queryPort = defineModel('queryPort')
const rconPort = defineModel('rconPort')

const serverPortWarning = ref('')
const poolExhausted = ref(false)

// The last ports the form set itself, each tracked on its own; any other value was typed
// by the admin and is not replaced when the game mod (and with it the default port or the
// offsets) changes. The server port starts at its initial value, then each pick. null for
// the query or RCON port means "not tracked yet": the port follows the server port.
const pickedPorts = { server: serverPort.value, query: null, rcon: null }

// The node store is shared with the node pages, so a node another view left
// there must not lend its pool to this form.
const portRanges = computed(() => {
  if (Number(node.value?.id) !== Number(dsId.value)) {
    return []
  }

  return parsePortRange(node.value?.metadata?.[PORT_RANGE_KEY]) ?? []
})

// The models are bound with v-model: a value assigned here reads back only after the
// parent re-renders, so derived ports are computed from the local port, not serverPort.value.
function setPorts({ keepEdited = false } = {}) {
  if (props.initialServerIp === selectedIp.value) {
    const port = parseInt(props.initialServerPort) || 27015;
    serverPort.value = port;

    const portDiff = getPortDiff();
    queryPort.value = parseInt(props.initialQueryPort) || port + portDiff[0];
    rconPort.value = parseInt(props.initialRconPort) || port + portDiff[1];

    poolExhausted.value = false;
    pickedPorts.server = port;
    pickedPorts.query = null;
    pickedPorts.rcon = null;

    return
  }

  const start = getDefaultPort();
  const [queryDiff, rconDiff] = getPortDiff();
  const portsOf = (port) => [port, port + queryDiff, port + rconDiff];
  // A typed query or RCON port stays in place, so the server port must not move onto it.
  // The port picked before is left alone: only the user can have typed a match with it.
  const typedPorts = keepEdited ? getTypedPorts() : [];
  const isFree = (port) => portsOf(port).every((p) => p >= MIN_PORT && p <= MAX_PORT && !isBusy(selectedIp.value, p))
      && (port === pickedPorts.server || !typedPorts.includes(port));
  const pool = portRanges.value;

  // A full pool leaves the port to the admin instead of picking one outside
  // it: the pool is often the only range the firewall forwards.
  const port = pool.length > 0
      ? findFreePort(pool, start, (port) => isFree(port) && portsOf(port).every((p) => inPortRange(pool, p)))
      : findFreePort([], start, isFree) ?? start;

  poolExhausted.value = port === null;
  serverPort.value = port;
  pickedPorts.server = port;

  // watch(serverPort) skips an unchanged value, so the offsets are applied here as well.
  correctPorts({ port, keepEdited });
}

function fetchNodeDetails() {
  nodeStore.fetchBusyPorts(checkPorts)

  // Only the pool is read from the node; without it the form picks as before.
  if (dsId.value > 0) {
    nodeStore.fetchNode().catch(() => {})
  }
}

// keepEdited leaves a query or RCON port the user typed in place.
function correctPorts({ port = serverPort.value, keepEdited = false } = {}) {
  const [queryDiff, rconDiff] = getPortDiff();

  if (!keepEdited || pickedPorts.query === null || queryPort.value === pickedPorts.query) {
    pickedPorts.query = port == null ? null : port + queryDiff;
    queryPort.value = pickedPorts.query;
  }

  if (!keepEdited || pickedPorts.rcon === null || rconPort.value === pickedPorts.rcon) {
    pickedPorts.rcon = port == null ? null : port + rconDiff;
    rconPort.value = pickedPorts.rcon;
  }
}

// The query and RCON ports correctPorts() leaves in place when called with keepEdited.
function getTypedPorts() {
  return [
    [queryPort.value, pickedPorts.query],
    [rconPort.value, pickedPorts.rcon],
  ]
    .filter(([value, picked]) => picked !== null && value !== picked)
    .map(([value]) => value);
}

function getExistsPortGameCode() {
  return DEFAULT_PORTS.hasOwnProperty(gameCode.value) ? gameCode.value : 'default';
}

function metadataInt(metadata, key) {
  const value = metadata?.[key];
  if (value === undefined || value === null || value === '') {
    return undefined;
  }

  const number = Number(value);

  return Number.isInteger(number) ? number : undefined;
}

function portMetadata(key) {
  const mod = selectedMod.value;
  // While another mod is loading, the store still holds the previous one.
  if (mod && String(mod.id) === String(selectedModId.value) && mod.game_code === gameCode.value) {
    const value = metadataInt(mod.metadata, key);
    if (value !== undefined) {
      return value;
    }
  }

  const game = games.value.find((g) => g.code === gameCode.value);

  return metadataInt(game?.metadata, key);
}

function getDefaultPort() {
  return portMetadata('default_port') ?? DEFAULT_PORTS[getExistsPortGameCode()];
}

function getPortDiff() {
  const fallback = PORT_DIFF[gameCode.value] || PORT_DIFF['default'];

  return [
    portMetadata('query_port_offset') ?? fallback[0],
    portMetadata('rcon_port_offset') ?? fallback[1],
  ];
}

function isBusy(serverIp, serverPort) {
  if (typeof props.initialServerIp !== 'undefined' && typeof props.initialServerPort !== 'undefined' && serverIp === props.initialServerIp && serverPort === props.initialServerPort) {
    return false;
  }

  const ips = WILDCARD_IPS.includes(serverIp)
      ? Object.keys(busyPorts.value)
      : [serverIp, ...WILDCARD_IPS];

  return ips.some((ip) => Object.hasOwn(busyPorts.value, ip) && busyPorts.value[ip].includes(serverPort));
}

function checkPorts() {
  if (selectedIp.value === props.initialServerIp && serverPort.value === props.initialServerPort) {
    serverPortWarning.value = '';
  }

  if (isBusy(selectedIp.value, serverPort.value)) {
    serverPortWarning.value = trans('validation.unique', { attribute: trans('labels.server_port') });
  } else {
    serverPortWarning.value = '';
  }
}

onMounted(() => {
  fetchNodeDetails()
});

watch(dsId, () => {
  fetchNodeDetails()
});

// Picking needs the busy ports and the node's pool, which may arrive after the ports were
// picked, and checkPorts() sees only the server port, so a busy query or RCON port would
// stay unnoticed. Pick again once either lands, unless the server port was typed meanwhile.
// The edit form keeps the server's own ports on its own address.
watch([busyPorts, portRanges], () => {
  if (
    selectedIp.value
    && props.initialServerIp !== selectedIp.value
    && serverPort.value === pickedPorts.server
  ) {
    setPorts({ keepEdited: true });
  }
});

watch(serverPort, (newVal, oldVal) => {
  if (serverPort.value != null) {
    serverPort.value = Number(serverPort.value);
  }
  correctPorts({ keepEdited: true });
  checkPorts();
  emit('update:serverPort', serverPort.value);
});

watch(rconPort, (newVal) => {
  emit('update:rconPort', rconPort.value);
});

watch(queryPort, (newVal) => {
  emit('update:queryPort', queryPort.value);
});

watch(selectedIp, (newIp, oldIp) => {
  if (newIp) {
    setPorts();
  }

  checkPorts();
});

watch(gameCode, () => {
  setPorts();
});

// Metadata arrives with the games list and the selected game mod, possibly after the game
// was chosen.
watch(() => [selectedModId.value, selectedMod.value?.id, games.value], () => {
  if (!gameCode.value || props.initialServerIp === selectedIp.value) {
    return;
  }

  if (serverPort.value === pickedPorts.server) {
    setPorts({ keepEdited: true });

    return;
  }

  correctPorts({ keepEdited: true });
});

</script>
