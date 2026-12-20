<script setup lang="ts">
import {Call} from '@wailsio/runtime'
import {onMounted,ref} from 'vue'
import {toast} from 'vue-sonner'
import Button from './components/ui/button/Button.vue'
import license from '../../LICENSE?raw'
const props=defineProps<{hasAccounts:boolean}>()
const emit=defineEmits<{reset:[]}>()
const checking=ref(false)
const results=ref<Record<string,boolean>>({})
const locked=ref(false)
const confirming=ref(false)
const keys=[['login','登录页直连'],['auth','账号接口'],['upload','上传接口']] as const
async function check(){
 checking.value=true
 try{results.value=await Call.ByName('app/core.ConfigManager.CheckEndpoints')}
 catch{toast.error('无法检测网络，请稍后重试')}
 finally{checking.value=false}
}
async function clear(){
 try{
 await Call.ByName('app/core.ConfigManager.ClearLocalAccounts')
 toast.success('本地账号和续传断点已清除')
 }catch{toast.error('清除未完成，请检查 Data 文件夹权限')}
 finally{confirming.value=false;locked.value=await Call.ByName('app/core.ConfigManager.AccountsLocked');emit('reset')}
}
onMounted(async()=>{
 locked.value=await Call.ByName('app/core.ConfigManager.AccountsLocked')
 if(!props.hasAccounts)void check()
})
</script>
<template>
<section class="portable w-full text-xs text-muted-foreground">
 <div v-if="locked" class="mb-3 text-amber-400">当前 Windows 用户无法解密账号。请先备份 Data，再清除本地账号并重新授权。</div>
 <div v-if="!hasAccounts||checking||Object.keys(results).length" class="mb-3 rounded-xl border p-4">
  <div class="flex items-center justify-between pb-3">
   <strong class="text-foreground">网络检测 · TLS</strong>
   <button type="button" :disabled="checking" @click="check">{{checking?'正在检测…':'重新检测'}}</button>
  </div>
  <div class="flex flex-wrap gap-3 justify-between">
   <div v-for="[id,label] in keys" :key="id">{{label}}
    <span :class="checking?'':results[id]?'text-emerald-400':'text-amber-400'">{{checking?'…':results[id]?'可达':'未通过'}}</span>
   </div>
  </div>
  <div v-if="!checking&&!results.login" class="mt-3 leading-5">此项未使用浏览器代理。浏览器能正常打开 Google 登录页即可继续授权。</div>
  <div v-if="!checking&&(!results.auth||!results.upload)" class="mt-2 leading-5">接口连接未通过，登录或上传可能失败。请检查系统网络路由。</div>
 </div>
 <div class="flex items-center justify-center gap-4 flex-wrap">
  <button v-if="hasAccounts&&!Object.keys(results).length" @click="check">检测网络</button>
  <button v-if="hasAccounts||locked" @click="confirming=true">清除所有本地账号</button>
  <span>便携版 · Data 目录</span>
 </div>
 <div v-if="confirming" class="mt-3 rounded-xl border p-3 text-foreground">
  <p>删除此目录中的全部账号和上传断点？本地原文件和云端相册不受影响。</p>
  <div class="flex gap-3 mt-2"><Button size="sm" variant="outline" @click="confirming=false">取消</Button><Button size="sm" variant="destructive" @click="clear">确认清除</Button></div>
 </div>
 <details class="mt-3 text-center"><summary>开源许可 · gotohp</summary><pre class="whitespace-pre-wrap text-left mt-2">{{license}}</pre></details>
</section>
</template>
<style scoped>.portable{--wails-draggable:none}.portable button,summary{cursor:pointer}.portable button:hover{text-decoration:underline}</style>
