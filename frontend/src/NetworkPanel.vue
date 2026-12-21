<script setup lang="ts">
import { computed, ref, onMounted, onUnmounted } from 'vue'
import { Call } from '@wailsio/runtime'
import Button from './components/ui/button/Button.vue'

const props = defineProps<{ compact?: boolean }>()

type Profile = {
  Threads: number
  Auto: boolean
  Switch: boolean
  Limit: number
  RPCLimit?: number
  NICs?: string[]
  Disabled: Record<string, boolean>
}
type NICInfo = {
  name: string
  ip: string
  index: number
  active: number
  speedKB: number
  bytes: number
  enabled: boolean
  online: boolean
}
type Lane = {
  IP: string
  Active: number
  Selected: boolean
  KB: number
  Test: number
  Slow: number
  Reason: string
  Until: number
}
type RPCStats = {
  used: number
  limit: number
  effective: number
  reserve: number
  waiting: number
  cooldownUntil: number
  waitReason: string
  rateLimits: number
  p50Ms: number
  p95Ms: number
}
type Snapshot = {
  window: number
  settings: Profile
  lanes: Lane[]
  note: string
  testing: boolean
  rpc?: RPCStats
  nics?: NICInfo[]
}

const modes = ['节能', '均衡', '极速', '极限']
const state = ref<Snapshot>()
const err = ref('')
const busy = ref(false)
const show = ref(false)
const amount = ref('0')
const rpcAmount = ref('400')
const nowSec = ref(Math.floor(Date.now() / 1000))

const call = (method: string, ...args: unknown[]) =>
  Call.ByName('app/core.ConfigManager.' + method, ...args)

const cooldownRemaining = computed(() => {
  const until = state.value?.rpc?.cooldownUntil || 0
  if (!until) return 0
  return Math.max(0, until - nowSec.value)
})

const enabledNICs = computed(() => (state.value?.nics || []).filter((n) => n.enabled))
const enabledOnlineNICs = computed(() => enabledNICs.value.filter((n) => n.online))

function formatNICSpeed(kb: number): string {
  if (!kb || kb <= 0) return '0 KB/s'
  if (kb >= 1000) return (kb / 1000).toFixed(2) + ' MB/s'
  return kb.toFixed(0) + ' KB/s'
}

function formatNICBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = bytes
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return v.toFixed(i >= 2 ? 2 : 0) + ' ' + units[i]
}

async function refreshNICs() {
  try {
    const data: Snapshot = JSON.parse(await call('RefreshNICs'))
    state.value = data
  } catch {
    err.value = '刷新网卡失败'
  }
}

function toggleNIC(name: string) {
  if (!state.value || busy.value) return
  const cur = new Set(state.value.settings.NICs || [])
  if (cur.has(name)) {
    cur.delete(name)
  } else {
    cur.add(name)
  }
  void save({ NICs: Array.from(cur) })
}

async function load(init = false) {
  try {
    const data: Snapshot = JSON.parse(await call('NetworkState'))
    state.value = data
    if (init) {
      amount.value = String(data.settings.Limit)
      rpcAmount.value = String(data.settings.RPCLimit || data.rpc?.limit || 400)
    }
  } catch {
    err.value = '无法读取调度配置'
  }
}

async function save(change: Partial<Profile>) {
  if (!state.value || busy.value) return
  busy.value = true
  try {
    err.value = ''
    await call('SaveNetwork', JSON.stringify({ ...state.value.settings, ...change }))
    await load(true)
  } catch {
    err.value = '保存失败，请保留至少一个地址，限速为 0 或 0.1–1000 MB/s，RPC 配额为 60–480 次/分'
  } finally {
    busy.value = false
  }
}

async function test() {
  try {
    await call('TestRoutes')
    await load()
  } catch {
    err.value = '测速暂不可用'
  }
}

function toggle(ip: string) {
  if (state.value) {
    void save({
      Disabled: { ...state.value.settings.Disabled, [ip]: !state.value.settings.Disabled[ip] },
    })
  }
}

let pollTimer: number
let clockTimer: number
onMounted(() => {
  void load(true)
  pollTimer = window.setInterval(() => {
    if (!busy.value) void load()
  }, props.compact ? 1000 : 2000)
  clockTimer = window.setInterval(() => {
    nowSec.value = Math.floor(Date.now() / 1000)
  }, 1000)
})
onUnmounted(() => {
  clearInterval(pollTimer)
  clearInterval(clockTimer)
})
</script>
<template>
  <section class="net">
    <div v-if="err" class="text-red-400">{{ err }}</div>
    <template v-if="state">
      <div class="line">
        <strong>{{ state.window ? '上传窗口 ' + state.window + ' / ' + state.settings.Threads : '系统路由 · ' + state.settings.Threads }} 路</strong>
        <span class="text-muted-foreground">{{ state.lanes.filter(l => l.Selected).length }} 个首选 IP · {{ state.settings.Limit ? state.settings.Limit + ' MB/s' : '不限速' }}</span>
      </div>

      <div v-if="state.rpc" class="rpc-row">
        <div class="line">
          <span>
            RPC 滚动配额 <b>{{ state.rpc.used }} / {{ state.rpc.effective }}</b> 次/分
            <span v-if="state.rpc.effective < state.rpc.limit" class="text-amber-400">（上限 {{ state.rpc.limit }}）</span>
          </span>
          <span v-if="cooldownRemaining > 0" class="text-amber-400 font-medium">
            429 冷却 {{ cooldownRemaining }}s
          </span>
          <span v-else-if="state.rpc.waiting > 0 && state.rpc.waitReason" class="text-sky-400">
            {{ state.rpc.waitReason }}（{{ state.rpc.waiting }}）
          </span>
          <span v-else-if="state.rpc.p50Ms > 0" class="text-muted-foreground">
            P50 {{ state.rpc.p50Ms }}ms · P95 {{ state.rpc.p95Ms }}ms
          </span>
          <span v-else class="text-muted-foreground">
            提交/相册预留 {{ state.rpc.reserve }}
          </span>
        </div>
        <div v-if="cooldownRemaining > 0" class="text-amber-400 text-[11px]">
          {{ state.rpc.waitReason || '触发 429 限流，冷却等待中' }} · 剩余 {{ cooldownRemaining }} 秒<span v-if="state.rpc.waiting > 0"> · 等待中 {{ state.rpc.waiting }}</span>
        </div>
      </div>

      <div v-if="compact && enabledNICs.length > 0" class="rpc-row">
        <div class="line">
          <strong class="text-emerald-400">
            {{ enabledOnlineNICs.length >= 2 ? `双流加速 · ${enabledOnlineNICs.length} 网卡叠加` : '指定网卡直连' }}
          </strong>
          <span class="text-muted-foreground">正文分流</span>
        </div>
        <div v-for="n in enabledNICs" :key="n.name" class="line text-[11px]">
          <span>
            <span :class="n.online ? 'text-emerald-400' : 'text-amber-400'">●</span>
            {{ n.name }}
            <span v-if="n.online" class="text-muted-foreground">({{ n.active }} 路)</span>
            <span v-else class="text-amber-400">(离线)</span>
          </span>
          <span class="tabular-nums">
            <b class="text-foreground">{{ formatNICSpeed(n.speedKB) }}</b>
            <span class="text-muted-foreground"> · {{ formatNICBytes(n.bytes) }}</span>
          </span>
        </div>
      </div>

      <template v-if="!compact">
        <div v-if="state.nics && state.nics.length > 0" class="rpc-row">
          <div class="line">
            <strong>多网卡双流加速</strong>
            <div class="flex items-center gap-2">
              <span
                :class="
                  enabledOnlineNICs.length >= 2
                    ? 'text-emerald-400 font-medium'
                    : enabledOnlineNICs.length === 1
                      ? 'text-sky-400'
                      : 'text-muted-foreground'
                "
              >
                {{
                  enabledOnlineNICs.length >= 2
                    ? `双流已开启 (${enabledOnlineNICs.length} 网卡)`
                    : enabledOnlineNICs.length === 1
                      ? '单网卡直连'
                      : '系统默认路由'
                }}
              </span>
              <button type="button" class="text-sky-400" @click="refreshNICs">刷新</button>
            </div>
          </div>
          <label v-for="n in state.nics" :key="n.name" class="line text-[11px] py-0.5">
            <span>
              <input
                type="checkbox"
                :disabled="busy"
                :checked="n.enabled"
                @change="toggleNIC(n.name)"
              >
              {{ n.name }}
              <span class="text-muted-foreground">{{ n.online ? n.ip : '已离线' }}</span>
            </span>
            <span v-if="n.bytes > 0" class="text-muted-foreground tabular-nums">
              已传 {{ formatNICBytes(n.bytes) }}
            </span>
          </label>
          <div class="text-[11px] text-muted-foreground">
            勾选 2 张以上网卡（如有线 + iPhone 热点）即可叠加带宽，随时取消勾选停用热点
          </div>
        </div>

        <div class="modes">
          <button
            v-for="(n, i) in [4, 8, 16, 32]"
            :key="n"
            :aria-pressed="state.settings.Threads === n"
            :disabled="busy"
            @click="save({ Threads: n })"
          >
            {{ modes[i] }}<br><b>{{ n }} 路</b>
          </button>
        </div>
        <div class="line">
          <label><input type="checkbox" :checked="state.settings.Auto" @change="save({ Auto: !state.settings.Auto })"> 自动优选</label>
          <label><input type="checkbox" :checked="state.settings.Switch" @change="save({ Switch: !state.settings.Switch })"> 断流换线</label>
          <button class="text-sky-400" @click="show = !show">{{ show ? '收起' : 'IP 管理' }}</button>
        </div>
        <div class="line">
          <label>总限速 <input v-model="amount" type="number" min="0" max="1000" step="0.1" class="w-14 rounded border p-1" @keydown.enter="save({ Limit: Number(amount), RPCLimit: Number(rpcAmount) })"> MB/s</label>
          <label>RPC <input v-model="rpcAmount" type="number" min="60" max="480" step="10" class="w-14 rounded border p-1" @keydown.enter="save({ Limit: Number(amount), RPCLimit: Number(rpcAmount) })"> /分</label>
          <Button size="sm" variant="outline" @click="save({ Limit: Number(amount), RPCLimit: Number(rpcAmount) })">应用</Button>
          <Button size="sm" variant="outline" :disabled="state.testing" @click="test">{{ state.testing ? '测速中…' : '一键测速' }}</Button>
        </div>
        <div class="text-muted-foreground">0 为不限速 · RPC 默认 400 次/分防 429 · 35 秒无进度自动隔离</div>
        <div v-if="show" class="list">
          <div class="text-muted-foreground">勾选可用 IP · 短请求测速仅供排序，单位 KB/s</div>
          <label v-for="l in state.lanes" :key="l.IP" class="line py-1.5 border-b">
            <span><input type="checkbox" :disabled="busy" :checked="!state.settings.Disabled[l.IP]" @change="toggle(l.IP)"> {{ l.IP }}</span>
            <span>{{ l.Test ? l.Test.toFixed(0) : '—' }}</span>
            <span :class="l.Until ? 'text-orange-400' : l.Selected ? 'text-emerald-400' : ''">{{ state.settings.Disabled[l.IP] ? '已停用' : l.Until ? '隔离 ' + Math.max(0, Math.ceil(l.Until - nowSec)) + 's' : l.Slow >= 2 ? '降级' : l.Selected ? '首选' : '备用' }}</span>
          </label>
        </div>
      </template>
      <div v-if="state.note" class="text-sky-400">{{ state.note }}</div>
    </template>
  </section>
</template>
<style scoped>
.net{width:100%;font-size:12px;line-height:1.5;border:1px solid var(--border);padding:12px;border-radius:14px;display:grid;gap:8px;--wails-draggable:none;font-variant-numeric:tabular-nums}
.line{display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:5px}
.rpc-row{display:grid;gap:3px;padding:6px 8px;border-radius:8px;background:color-mix(in oklab,var(--secondary) 55%,transparent)}
.modes{display:grid;grid-template-columns:repeat(4,1fr);gap:6px}
.modes button{background:var(--secondary);padding:7px 0;border-radius:9px}
.modes button[aria-pressed=true]{background:#075985;color:#e0f2fe;box-shadow:inset 0 0 0 1px #38bdf8}
button,label,input{cursor:pointer}input{accent-color:#38bdf8;vertical-align:middle}
.list{max-height:240px;overflow:auto;padding-right:6px}
</style>
