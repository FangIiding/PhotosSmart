<script setup lang="ts">
import {ref,onMounted,onUnmounted} from 'vue'
import {Call} from '@wailsio/runtime'
import Button from './components/ui/button/Button.vue'
defineProps<{ compact?:boolean }>()
type Profile={Threads:number;Auto:boolean;Switch:boolean;Limit:number;Disabled:Record<string,boolean>}
type Lane={IP:string;Active:number;Selected:boolean;KB:number;Test:number;Slow:number;Reason:string;Until:number}
type Snapshot={window:number;settings:Profile;lanes:Lane[];note:string;testing:boolean}
const modes=['节能','均衡','极速','极限']
const state=ref<Snapshot>()
const err=ref('')
const busy=ref(false)
const show=ref(false)
const amount=ref('0')
const call=(method:string,...args:unknown[])=>Call.ByName('app/core.ConfigManager.'+method,...args)
async function load(init=false){
 try{
 const data:Snapshot=JSON.parse(await call('NetworkState'))
 state.value=data
 if(init)amount.value=String(data.settings.Limit)
 }catch{err.value='无法读取调度配置'}
}
async function save(change:Partial<Profile>){
 if(!state.value||busy.value)return
 busy.value=true
 try{
 err.value=''
 await call('SaveNetwork',JSON.stringify({...state.value.settings,...change}))
 await load(true)
 }catch{err.value='保存失败，请保留至少一个地址，限速为 0 或 0.1–1000 MB/s'}
 finally{busy.value=false}
}
async function test(){
 try{await call('TestRoutes');await load()}catch{err.value='测速暂不可用'}
}
function toggle(ip:string){
 if(state.value)void save({Disabled:{...state.value.settings.Disabled,[ip]:!state.value.settings.Disabled[ip]}})
}
let timer:number
onMounted(()=>{void load(true);timer=window.setInterval(()=>{if(!busy.value)void load()},2000)})
onUnmounted(()=>clearInterval(timer))
</script>
<template>
<section class="net">
 <div v-if="err" class="text-red-400">{{err}}</div>
 <template v-if="state">
  <div class="line"><strong>{{state.window ? "上传与提交各 "+state.window+" / "+state.settings.Threads : "系统路由 · "+state.settings.Threads}} 路</strong><span class="text-muted-foreground">{{state.lanes.filter(l=>l.Selected).length}} 个首选 IP · {{state.settings.Limit?state.settings.Limit+' MB/s':'不限速'}}</span></div>
  <template v-if="!compact">
   <div class="modes">
    <button v-for="(n,i) in [4,8,16,32]" :key="n" :aria-pressed="state.settings.Threads===n" :disabled="busy" @click="save({Threads:n})">
     {{modes[i]}}<br><b>{{n}} 路</b>
    </button>
   </div>
   <div class="line">
    <label><input type="checkbox" :checked="state.settings.Auto" @change="save({Auto:!state.settings.Auto})"> 自动优选</label>
    <label><input type="checkbox" :checked="state.settings.Switch" @change="save({Switch:!state.settings.Switch})"> 断流换线</label>
    <button class="text-sky-400" @click="show=!show">{{show?'收起':'IP 管理'}}</button>
   </div>
   <div class="line">
    <label>总限速 <input v-model="amount" type="number" min="0" max="1000" step="0.1" class="w-16 rounded border p-1" @keydown.enter="save({Limit:Number(amount)})"> MB/s</label>
    <Button size="sm" variant="outline" @click="save({Limit:Number(amount)})">应用</Button>
    <Button size="sm" variant="outline" :disabled="state.testing" @click="test">{{state.testing?'测速中…':'一键测速'}}</Button>
   </div>
   <div class="text-muted-foreground">0 为不限速 · 单 IP 最多 2 路 · 35 秒无进度自动隔离</div>
   <div v-if="show" class="list">
    <div class="text-muted-foreground">勾选可用 IP · 短请求测速仅供排序，单位 KB/s</div>
    <label v-for="l in state.lanes" :key="l.IP" class="line py-1.5 border-b">
     <span><input type="checkbox" :disabled="busy" :checked="!state.settings.Disabled[l.IP]" @change="toggle(l.IP)"> {{l.IP}}</span>
     <span>{{l.Test?l.Test.toFixed(0):'—'}}</span>
     <span :class="l.Until?'text-orange-400':l.Selected?'text-emerald-400':''">{{state.settings.Disabled[l.IP]?'已停用':l.Until?'隔离 '+Math.max(0,Math.ceil(l.Until-Date.now()/1000))+'s':l.Slow>=2?'降级':l.Selected?'首选':'备用'}}</span>
    </label>
   </div>
  </template>
  <div v-if="state.note" class="text-sky-400">{{state.note}}</div>
 </template>
</section>
</template>
<style scoped>
.net{width:100%;font-size:12px;line-height:1.5;border:1px solid var(--border);padding:12px;border-radius:14px;display:grid;gap:10px;--wails-draggable:none;font-variant-numeric:tabular-nums}
.line{display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:5px}
.modes{display:grid;grid-template-columns:repeat(4,1fr);gap:6px}
.modes button{background:var(--secondary);padding:7px 0;border-radius:9px}
.modes button[aria-pressed=true]{background:#075985;color:#e0f2fe;box-shadow:inset 0 0 0 1px #38bdf8}
button,label,input{cursor:pointer}input{accent-color:#38bdf8;vertical-align:middle}
.list{max-height:240px;overflow:auto;padding-right:6px}
</style>
