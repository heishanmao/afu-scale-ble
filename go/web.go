package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

const pageHTML = `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<title>体脂秤实时数据 · R28S · Go版</title>
<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.1/dist/chart.umd.min.js"></script>
<style>body{font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;margin:12px auto;max-width:1200px;color:#222;background:#fafafa}
h1{font-size:18px;margin:0 0 6px}.note{color:#888;font-size:12px}.card{background:#fff;border:1px solid #e5e5e5;border-radius:8px;padding:12px;margin-bottom:10px}
.badge{display:inline-block;padding:3px 9px;margin-left:6px;border-radius:10px;background:#eef4ff;color:#2563eb;font-size:12px;font-weight:500}
.badge.low{background:#fdecec;color:#c62828}
table{border-collapse:collapse;width:100%;font-size:12px}th,td{border-bottom:1px solid #eee;padding:4px 6px;text-align:left}th{background:#f5f5f5}
.chart{height:190px}
.agg{display:inline-block;margin-left:5px;padding:1px 5px;border-radius:8px;background:#f1f1f1;color:#999;font-size:10px}
#result{display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:10;align-items:center;justify-content:center}
#result .box{background:#fff;border-radius:16px;padding:36px 48px;text-align:center;min-width:300px}
#result .label{font-size:15px;color:#777}
#result .big{font-size:54px;font-weight:500;margin:10px 0}
#result .unit{font-size:18px;color:#999;margin-left:4px}
#result .sub{font-size:13px;color:#888;margin-top:8px}
#result .dots{font-size:20px;color:#ccc;letter-spacing:8px;margin-top:16px}
#result .dot.on{color:#2563eb}
.cfg-toggle{cursor:pointer;user-select:none;color:#2563eb;font-weight:500}
.cfg-panel{display:none;margin-top:12px;border-top:1px solid #eee;padding-top:12px}
.cfg-table input,.cfg-table select{width:100%;box-sizing:border-box;padding:4px 6px;border:1px solid #ddd;border-radius:4px;font-size:12px}
.cfg-table input.w-id{width:70px}.cfg-table input.w-num{width:60px}
.cfg-actions{margin-top:10px;display:flex;gap:8px;align-items:center}
.cfg-btn{padding:5px 14px;border:1px solid #2563eb;background:#2563eb;color:#fff;border-radius:5px;cursor:pointer;font-size:13px}
.cfg-btn.ghost{background:#fff;color:#2563eb}
.cfg-btn.danger{background:#fff;color:#c62828;border-color:#c62828}
.cfg-msg{font-size:12px;margin-left:8px}.cfg-msg.ok{color:#0a8f4d}.cfg-msg.err{color:#c62828}
.i-head{font-size:14px;font-weight:500;margin:0 0 3px}
.i-params{display:flex;flex-wrap:wrap;gap:8px;align-items:center;margin:8px 0 10px;font-size:12px;color:#888}
.i-params select,.i-params input{padding:3px 6px;border:1px solid #ddd;border-radius:4px;font-size:12px;color:#222;background:#fff}
.i-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(128px,1fr));gap:8px}
.i-cell{background:#f7f9fc;border-radius:6px;padding:8px 10px}
.i-label{font-size:11px;color:#888}
.i-val{font-size:18px;font-weight:500;margin:2px 0}
.i-unit{font-size:11px;color:#999;margin-left:3px}
.i-sub{font-size:10px;color:#999;line-height:1.35}
.i-note{font-size:11px;color:#aaa;margin-top:8px;line-height:1.45}
</style></head><body>
<h1>体脂秤实时数据</h1><p class="note">R28S 常驻监听 · 踩一下即记录 · <a href="/api/data">原始数据</a> · 明细保留 1 天，更早按天汇总 · 一图双轴 · 实线晨起值 / 虚线日均 · <span style="color:#aaa">Go v5.3</span></p>
<div class="card"><div class="i-head">体重与体成分趋势 <span class="note">左轴 kg · 右轴 % · 实线晨起值 / 虚线日均</span></div><div class="chart" style="height:230px"><canvas id="c"></canvas></div><div style="margin-top:6px">秤电量：<span id="battery" class="badge">--</span><span class="note" id="batNote"></span></div></div>
<div class="card">
 <div class="i-head">数据洞察 <span class="note">基于最新一次完整测量</span></div>
 <div class="i-params">
  成员 <select id="iMember" onchange="renderInsight()"></select>
  活动量 <select id="iAct" onchange="renderInsight()">
   <option value="1.2">久坐（几乎不运动）</option>
   <option value="1.375" selected>轻度活动（每周 1-3 天）</option>
   <option value="1.55">中度运动（每周 3-5 天）</option>
   <option value="1.725">高强度（每周 6-7 天）</option>
  </select>
  目标体脂 <input id="iTargetBf" type="number" min="5" max="40" value="15" onchange="renderInsight()"> %
 </div>
 <div class="i-grid" id="iGrid"></div>
 <div class="i-note" id="iNote"></div>
</div>
<div class="card"><table><thead><tr><th>时间</th><th>成员</th><th>体重(kg)</th><th>差值(kg)</th><th>阻抗(Ω)</th><th>体脂(%)</th><th>BMI</th><th>电量</th></tr></thead><tbody id="tb"></tbody></table></div>
<div class="card">
 <div class="cfg-toggle" onclick="toggleCfg()">⚙ 成员配置（修改信息 / 添加家人）</div>
 <div class="cfg-panel" id="cfgPanel">
  <div class="note" style="margin-bottom:8px">id 唯一不可重复；出生日期支持 199109 / 1991-09 / 1991-09-15；地址填秤的 MAC（多台秤按地址区分成员，留空则用第一个成员）。</div>
  <table class="cfg-table"><thead><tr><th>ID</th><th>姓名</th><th>性别</th><th>出生日期</th><th>身高cm</th><th>MAC地址</th><th></th></tr></thead><tbody id="cfgTb"></tbody></table>
  <div class="cfg-actions">
   <button class="cfg-btn ghost" onclick="addMember()">+ 添加成员</button>
   <button class="cfg-btn" onclick="saveMembers()">保存配置</button>
   <button class="cfg-btn ghost" onclick="loadMembersCfg()">重新载入</button>
   <span class="cfg-msg" id="cfgMsg"></span>
  </div>
 </div>
</div>
<div id="result"><div class="box">
 <div class="label" id="rlabel"></div>
 <div class="big"><span id="rval"></span><span class="unit" id="runit"></span></div>
 <div class="sub" id="rsub"></div>
 <div class="dots" id="rdots"></div>
</div></div>
<script>
let chart=null, lastTime=null, timer=null, lastChartSig=null;
const STEPS=[
 {k:'weight_kg', label:'体重', unit:'kg', get:(r)=>r.weight_kg, sub:(r)=>r.stable?'读数已稳定':'测量中'},
 {k:'weight_delta', label:'体重差值', unit:'kg', get:(r)=>r.weight_delta,
    fmt:(v)=>(v>0?'+':'')+v.toFixed(2),
    sub:(r)=>r.weight_delta>0?'比上次增加':r.weight_delta<0?'比上次减少':'与上次持平'},
 {k:'body_fat_percent', label:'体脂率', unit:'%', get:(r)=>r.body_estimation&&r.body_estimation.body_fat_percent, sub:(r)=>'本地 BIA 估算'},
 {k:'bmi', label:'BMI', unit:'', get:(r)=>r.bmi, sub:(r)=>r.bmi? (r.bmi<18.5?'偏瘦':r.bmi<24?'正常':r.bmi<28?'偏重':'肥胖'):''},
 {k:'muscle_mass_kg', label:'肌肉量', unit:'kg', get:(r)=>r.body_estimation&&r.body_estimation.muscle_mass_kg, sub:(r)=>'本地 BIA 估算'},
 {k:'battery', label:'秤电量', unit:'%', get:(r)=>r.battery,
    sub:(r)=>r.battery>=50?'电量充足':r.battery>=20?'电量偏低':'电量不足，请更换电池'}
];
// ===== 数据洞察：派生指标（全部基于已有数据，前端计算）=====
let allRows=[], allMembers=[];
// 图表只按天画：实线取当天最早一次有效测量，虚线取当天所有测量的均值
function dailyRows(rows){
 const map=new Map();
 rows.slice().sort((a,b)=>a.time<b.time?-1:1).forEach(x=>{
  const day=x.time.slice(0,10);
  let d=map.get(day);
  if(!d){ d={time:day+'T08:00:00',weight_kg:null,avg:null,isAgg:false,sum:0,n:0,bfSum:0,bfN:0,musSum:0,musN:0,body_estimation:null}; map.set(day,d); }
  if(x.aggregated){
   d.isAgg=true; d.weight_kg=x.weight_kg;
   d.avg=(x.weight_avg!=null?x.weight_avg:x.weight_kg);
   d.bfAvg=(x.body_fat_avg!=null?x.body_fat_avg:(x.body_estimation&&x.body_estimation.body_fat_percent));
   d.musAvg=(x.muscle_avg!=null?x.muscle_avg:(x.body_estimation&&x.body_estimation.muscle_percent));
   d.body_estimation=x.body_estimation;
   return;
  }
  if(d.isAgg) return;
  if(!(x.weight_kg>2)) return;
  d.sum+=x.weight_kg; d.n++;
  if(d.weight_kg==null) d.weight_kg=x.weight_kg;
  const b=x.body_estimation;
  if(b&&b.body_fat_percent!=null){d.bfSum+=b.body_fat_percent;d.bfN++;}
  if(b&&b.muscle_percent!=null){d.musSum+=b.muscle_percent;d.musN++;}
  if(!d.body_estimation&&b) d.body_estimation=b;
 });
 const out=[...map.values()].filter(x=>x.weight_kg!=null).map(x=>{
  if(x.n>0) x.avg=Math.round(x.sum/x.n*100)/100;
  if(x.bfN>0) x.bfAvg=Math.round(x.bfSum/x.bfN*10)/10;
  if(x.musN>0) x.musAvg=Math.round(x.musSum/x.musN*10)/10;
  return x;
 });
 return out.sort((a,b)=>a.time<b.time?-1:1);
}
function ageFromBirth(birth){
 if(!birth)return 0;
 const s=String(birth).replace(/[^\d]/g,'');
 if(s.length<4)return 0;
 const y=parseInt(s.slice(0,4));
 const yyyy=new Date().getFullYear();
 return yyyy-y;
}
function cell(label,val,unit,sub){
 return '<div class="i-cell"><div class="i-label">'+label+'</div><div class="i-val">'+val+'<span class="i-unit">'+(unit||'')+'</span></div>'+(sub?'<div class="i-sub">'+sub+'</div>':'')+'</div>';
}
function renderInsight(){
 const sel=document.getElementById('iMember');
 const mid=sel.value|| (allRows[0]&&allRows[0].member_id);
 if(!mid){document.getElementById('iGrid').innerHTML='';return;}
 const mine=allRows.filter(x=>x.member_id===mid).slice().reverse(); // 正序：旧→新
 if(!mine.length){document.getElementById('iGrid').innerHTML='';return;}
 const m=allMembers.find(x=>x.id===mid)||{};
 // 取最新一条有体脂估算的记录（年龄/身高也来自它的快照）
 const withBf=mine.filter(x=>x.body_estimation).slice().reverse();
 const r=withBf[0]||mine[mine.length-1];
 const be=r.body_estimation||{};
 const w=r.weight_kg;
 const h=(r.profile_snapshot&&r.profile_snapshot.height)||m.height||0;
 const age=(r.profile_snapshot&&r.profile_snapshot.age)||ageFromBirth(m.birth)||0;
 const sex=(r.profile_snapshot&&r.profile_snapshot.sex)||m.sex||'male';
 const male=sex==='male';
 const hm=h/100, h2=hm*hm;
 const act=parseFloat(document.getElementById('iAct').value)||1.375;
 const targetBf=Math.max(5,Math.min(40,parseFloat(document.getElementById('iTargetBf').value)||15));
 let html='';
 // ① BMR / TDEE（Mifflin-St Jeor，硬数据）
 if(w>0&&h>0&&age>0){
  const bmr=Math.round(10*w+6.25*h-5*age+(male?5:-161));
  html+=cell('基础代谢 BMR',bmr,'kcal/天','Mifflin-St Jeor 公式');
  html+=cell('每日消耗 TDEE',Math.round(bmr*act),'kcal/天','BMR × 活动系数 '+act);
  const idealLo=18.5*h2, idealHi=23.9*h2;
  html+=cell('理想体重区间',idealLo.toFixed(1)+'–'+idealHi.toFixed(1),'kg','按 BMI 18.5–23.9 反推');
 }else{
  html+=cell('基础代谢 BMR','—','','缺身高/年龄，请在成员配置补全');
 }
 // ② FFMI 去脂指数
 const ffm=be.fat_free_mass_kg;
 if(ffm&&h2>0){
  const ffmi=ffm/h2;
  const tag= male ? (ffmi<17?'偏低':ffmi<=21?'正常范围':ffmi<=25?'肌肉发达':'>25 偏高') : (ffmi<14?'偏低':ffmi<=17?'正常范围':ffmi<=20?'肌肉发达':'>20 偏高');
  html+=cell('去脂指数 FFMI',ffmi.toFixed(1),'',tag+'（用去脂体重算）');
 }
 // ③ 目标体重（按目标体脂率、去脂体重不变反推）
 if(ffm&&ffm>0){
  const targetW=ffm/(1-targetBf/100);
  const diff=targetW-w;
  const sub=diff>0.2?('需增加约 '+diff.toFixed(1)+'kg（以增肌为主）'):diff<-0.2?('需减少约 '+(-diff).toFixed(1)+'kg（以减脂为主）'):'已接近目标体重';
  html+=cell('目标体重',targetW.toFixed(1),'kg','按目标体脂 '+targetBf+'% 反推');
  html+=cell('距目标',(diff>0?'+':'')+diff.toFixed(1),'kg',sub);
 }
 // ④ 营养建议
 if(ffm&&ffm>0) html+=cell('蛋白质建议',Math.round(1.6*ffm),'g/天','按去脂体重 1.6g/kg');
 if(w>0) html+=cell('饮水建议',(0.035*w).toFixed(1),'L/天','按体重 35ml/kg');
 // ⑤ 趋势：7 日移动平均 + 周变化速率
 if(mine.length>=2){
  const last=mine[mine.length-1];
  const t=new Date(last.time.replace('T',' ')+' CST').getTime();
  const cutoff=t-7*86400000;
  const recent=mine.filter(x=>{const tt=new Date(x.time.replace('T',' ')+' CST').getTime();return tt>=cutoff&&x.weight_kg>2;});
  if(recent.length){
   const avg=recent.reduce((a,b)=>a+b.weight_kg,0)/recent.length;
   html+=cell('近 7 日均重',avg.toFixed(2),'kg',recent.length+' 次测量均值（平滑水分波动）');
  }
  const older=mine.filter(x=>{const tt=new Date(x.time.replace('T',' ')+' CST').getTime();return tt<cutoff&&x.weight_kg>2;});
  if(recent.length&&older.length){
   const oldAvg=older[older.length-1].weight_kg;
   const rate=(last.weight_kg-oldAvg)/7*7;
   html+=cell('周变化速率',(rate>0?'+':'')+rate.toFixed(2),'kg/周','以 7 天前读数对比');
  }
 }
 document.getElementById('iGrid').innerHTML=html;
 document.getElementById('iNote').innerHTML='BMR / TDEE / 理想体重区间基于体重·身高·年龄·性别（硬数据），可信度高；FFMI 用到去脂体重、目标体重与营养建议依赖 BIA 体脂估算，带一定误差。趋势类需积累多天数据才稳。';
}
function showResult(r){
 const box=document.getElementById('result');
 const steps=STEPS.filter(s=>{const v=s.get(r); return v!==undefined&&v!==null;});
 let i=0;
 function render(){
  const s=steps[i]; const v=s.get(r);
  document.getElementById('rlabel').textContent=(r.member_name||'')+' · '+s.label;
  document.getElementById('rval').textContent=s.fmt?s.fmt(v):v;
  document.getElementById('runit').textContent=s.unit;
  document.getElementById('rsub').textContent=s.sub(r);
  document.getElementById('rdots').innerHTML=steps.map((_,j)=>'<span class="dot'+(j===i?' on':'')+'">●</span>').join('');
  i=(i+1)%steps.length;
 }
 render(); box.style.display='flex';
 if(timer)clearInterval(timer); timer=setInterval(render,1800);
 setTimeout(()=>{box.style.display='none'; if(timer)clearInterval(timer);}, steps.length*1800+2500);
}
 async function load(){
 const r=await fetch('/api/data'); const d=await r.json();
 allRows=d.rows.slice(); allMembers=d.members||[];
 // 成员下拉（保留当前选择）
 const msel=document.getElementById('iMember');
 const prev=msel.value;
 msel.innerHTML=allMembers.map(m=>'<option value="'+m.id+'">'+m.name+'</option>').join('')||'<option value="">无成员</option>';
 if(prev&&allMembers.some(m=>m.id===prev))msel.value=prev;
 renderInsight();
 const rows=d.rows.slice().reverse();
 rows.forEach((x,i)=>{
   let prev=null;
   for(let j=i+1;j<rows.length;j++){ if(rows[j].member_id===x.member_id){prev=rows[j];break;} }
   x.weight_delta = prev? Math.round((x.weight_kg-prev.weight_kg)*100)/100 : null;
 });
 document.getElementById('tb').innerHTML=rows.map(x=>{const b=x.body_estimation||{};
  const dl=(x.weight_delta===null||x.weight_delta===undefined)?'-':((x.weight_delta>0?'+':'')+x.weight_delta.toFixed(2));
  const bat=(x.battery===undefined||x.battery===null)?'-':x.battery+'%';
  const agg=x.aggregated?'<span class="agg">日汇总</span>':'';
  const tip=x.aggregated?(' title="日均 '+x.weight_avg+'kg / '+x.weight_min+'-'+x.weight_max+'kg / '+x.samples+'次"'):'';
  return '<tr><td>'+x.time+agg+'</td><td>'+(x.member_name||'')+'</td><td'+tip+'>'+x.weight_kg+'</td><td>'+dl+'</td><td>'+((x.impedance||[]).join('/')||'-')+'</td><td>'+(b.body_fat_percent??'-')+'</td><td>'+(x.bmi??'-')+'</td><td>'+bat+'</td></tr>';}).join('');
 // 顶部电量徽章：取最新一条有电量的记录
 const batRow=rows.find(x=>x.battery!==undefined&&x.battery!==null);
 if(batRow){
  const el=document.getElementById('battery');
  el.textContent=batRow.battery+'%';
  el.className='badge'+(batRow.battery<20?' low':'');
  document.getElementById('batNote').textContent='（'+batRow.time+' 读数）';
 }
 // 图表按天聚合：一天一个点，双轴合并体重与体成分
 const daily=dailyRows(d.rows);
 const sig=JSON.stringify(daily.map(x=>[x.time,x.weight_kg,x.avg,x.body_estimation&&x.body_estimation.body_fat_percent,x.body_estimation&&x.body_estimation.muscle_percent,x.bfAvg,x.musAvg]));
 if(sig!==lastChartSig){
  lastChartSig=sig;
  const labels=daily.map(x=>x.time.slice(5,10));
  // 数组必须与 labels 等长，缺阻抗的天用 null 留空位，避免错点
  const bf=daily.map(x=>x.body_estimation?x.body_estimation.body_fat_percent:null);
  const bfa=daily.map(x=>x.bfAvg);
  const mu=daily.map(x=>x.body_estimation?x.body_estimation.muscle_percent:null);
  const mua=daily.map(x=>x.musAvg);
  if(chart)chart.destroy();
  chart=new Chart(document.getElementById('c'),{type:'line',data:{labels,datasets:[
   {label:'晨起体重 kg',data:daily.map(x=>x.weight_kg),borderColor:'#2563eb',yAxisID:'y',tension:.3,pointRadius:4},
   {label:'日均体重 kg',data:daily.map(x=>x.avg),borderColor:'#9aa8bd',borderDash:[5,4],yAxisID:'y',tension:.3,pointRadius:2},
   {label:'体脂率 %',data:bf,borderColor:'#e07b39',yAxisID:'y1',tension:.3,pointRadius:3},
   {label:'体脂日均 %',data:bfa,borderColor:'#e07b39',borderDash:[5,4],yAxisID:'y1',tension:.3,pointRadius:2},
   {label:'肌肉率 %',data:mu,borderColor:'#2e9e6b',yAxisID:'y1',tension:.3,pointRadius:3},
   {label:'肌肉日均 %',data:mua,borderColor:'#2e9e6b',borderDash:[5,4],yAxisID:'y1',tension:.3,pointRadius:2}
  ]},
   options:{responsive:true,maintainAspectRatio:false,
    plugins:{legend:{position:'bottom',labels:{boxWidth:12,font:{size:10}}}},
    scales:{y:{position:'left',title:{display:true,text:'kg'}},
            y1:{position:'right',min:0,max:100,title:{display:true,text:'%'},grid:{drawOnChartArea:false}}}}});
 }
 if(rows.length){const t=rows[0].time; if(lastTime!==null && t!==lastTime) showResult(rows[0]); lastTime=t;}
}
// ===== 成员配置 =====
function toggleCfg(){
 const p=document.getElementById('cfgPanel');
 p.style.display = p.style.display==='block' ? 'none' : 'block';
 if(p.style.display==='block' && !document.getElementById('cfgTb').children.length) loadMembersCfg();
}
function cfgMsg(text,type){
 const el=document.getElementById('cfgMsg'); el.textContent=text; el.className='cfg-msg'+(type?' '+type:'');
}
function memberRow(m){
 const tr=document.createElement('tr');
 tr.innerHTML='<td><input class="w-id" value="'+(m.id||'')+'" data-f="id"></td>'+
  '<td><input value="'+(m.name||'')+'" data-f="name"></td>'+
  '<td><select data-f="sex"><option value="male"'+(m.sex==='male'?' selected':'')+'>男</option><option value="female"'+(m.sex==='female'?' selected':'')+'>女</option></select></td>'+
  '<td><input value="'+(m.birth||'')+'" data-f="birth" placeholder="199109"></td>'+
  '<td><input class="w-num" type="number" value="'+(m.height||'')+'" data-f="height"></td>'+
  '<td><input value="'+(m.address||'')+'" data-f="address" placeholder="AA:BB:CC:..."></td>'+
  '<td><button class="cfg-btn danger" onclick="this.closest(\'tr\').remove()">删</button></td>';
 return tr;
}
async function loadMembersCfg(){
 try{
  const r=await fetch('/api/profiles'); const d=await r.json();
  const tb=document.getElementById('cfgTb'); tb.innerHTML='';
  (d.members||[]).forEach(m=>tb.appendChild(memberRow(m)));
  cfgMsg('已载入 '+(d.members||[]).length+' 名成员');
 }catch(e){ cfgMsg('载入失败: '+e, 'err'); }
}
function addMember(){
 const tb=document.getElementById('cfgTb');
 tb.appendChild(memberRow({id:'',name:'',sex:'male',birth:'',height:170,address:''}));
}
async function saveMembers(){
 const rows=[];
 document.querySelectorAll('#cfgTb tr').forEach(tr=>{
  const m={};
  tr.querySelectorAll('[data-f]').forEach(el=>{
   const f=el.dataset.f;
   m[f] = f==='height' ? parseFloat(el.value)||0 : el.value.trim();
  });
  rows.push(m);
 });
 cfgMsg('保存中...');
 try{
  const r=await fetch('/api/profiles',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({members:rows})});
  const txt=await r.text();
  if(r.ok){ cfgMsg('✓ 已保存 '+rows.length+' 名成员','ok'); load(); }
  else cfgMsg('保存失败: '+txt,'err');
 }catch(e){ cfgMsg('保存失败: '+e,'err'); }
}
load(); setInterval(load,3000);
</script></body></html>`

func readRows() []map[string]interface{} {
	return readAllRecords()
}

// publicBodyData 给外部卡片用的极简视图：只保留 Scott，按天一条。
// 字段仅 date / weight_kg / bmi / body_fat_percent / muscle_percent / battery。
// 不输出成员列表、设备信息、原始采样和其余身体成分。
func publicBodyData(rows []map[string]interface{}, days int) map[string]interface{} {
	cutoff := ""
	if days > 0 {
		cutoff = nowLocal().AddDate(0, 0, -days).Format("2006-01-02")
	}

	type daily struct {
		date      string
		weight    float64
		bmi       float64
		bodyFat   float64
		musclePct float64
		battery   float64 // -1 表示当天没有电量读数
	}
	byDay := map[string]*daily{}

	for _, rec := range rows {
		name, _ := rec["member_name"].(string)
		if !strings.EqualFold(name, "Scott") {
			continue
		}
		date := recordDate(rec)
		if cutoff != "" && date < cutoff {
			continue
		}
		d, ok := byDay[date]
		if !ok {
			d = &daily{date: date, battery: -1}
			byDay[date] = d
		}
		// 体重取当天第一条有效值（日汇总的 weight_kg 本身就是代表值）。
		if w, ok := toFloat(rec["weight_kg"]); ok && w > 2 && d.weight == 0 {
			d.weight = roundTo(w, 2)
		}
		if v, ok := toFloat(rec["bmi"]); ok && v > 0 && d.bmi == 0 {
			d.bmi = roundTo(v, 1)
		}
		// 电量取当天最新一次有读数的记录。
		if v, ok := toFloat(rec["battery"]); ok && v >= 0 {
			d.battery = v
		}
		if v, ok := toFloat(rec["body_fat_percent"]); ok && v > 0 && d.bodyFat == 0 {
			d.bodyFat = roundTo(v, 1)
		}
		if be, ok := rec["body_estimation"].(map[string]interface{}); ok {
			if d.bodyFat == 0 {
				if v, ok := toFloat(be["body_fat_percent"]); ok && v > 0 {
					d.bodyFat = roundTo(v, 1)
				}
			}
			if d.musclePct == 0 {
				if v, ok := toFloat(be["muscle_percent"]); ok && v > 0 {
					d.musclePct = roundTo(v, 1)
				}
			}
		}
	}

	keys := make([]string, 0, len(byDay))
	for k := range byDay {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]interface{}, 0, len(keys))
	for _, k := range keys {
		d := byDay[k]
		item := map[string]interface{}{"date": d.date}
		if d.weight > 0 {
			item["weight_kg"] = d.weight
		}
		if d.bmi > 0 {
			item["bmi"] = d.bmi
		}
		if d.bodyFat > 0 {
			item["body_fat_percent"] = d.bodyFat
		}
		if d.musclePct > 0 {
			item["muscle_percent"] = d.musclePct
		}
		if d.battery >= 0 {
			item["battery"] = d.battery
		}
		out = append(out, item)
	}

	return map[string]interface{}{
		"ok":           true,
		"generated_at": nowLocal().Format("2006-01-02T15:04:05"),
		"days":         out,
	}
}

func startHTTP() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
		var resp interface{}
		if r.URL.Query().Get("view") == "public" {
			days := 90
			if s := r.URL.Query().Get("days"); s != "" {
				if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 3650 {
					days = n
				}
			}
			resp = publicBodyData(readRows(), days)
		} else {
			resp = map[string]interface{}{
				"members": loadMembers(),
				"rows":    readRows(),
			}
		}
		b, _ := json.Marshal(resp)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		_, _ = w.Write(b)
	})
	// 成员配置：GET 读取 / POST 保存 profiles.json
	mux.HandleFunc("/api/profiles", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet {
			resp := map[string]interface{}{"members": loadMembers()}
			b, _ := json.Marshal(resp)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(b)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		var req struct {
			Members []Member `json:"members"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		// 校验：至少一个成员，字段完整，id 唯一
		if len(req.Members) == 0 {
			http.Error(w, "至少需要一名成员", http.StatusBadRequest)
			return
		}
		seen := map[string]bool{}
		for _, m := range req.Members {
			if strings.TrimSpace(m.ID) == "" || strings.TrimSpace(m.Name) == "" {
				http.Error(w, "成员 id 和姓名不能为空", http.StatusBadRequest)
				return
			}
			if seen[m.ID] {
				http.Error(w, "成员 id 重复: "+m.ID, http.StatusBadRequest)
				return
			}
			seen[m.ID] = true
			if m.Height <= 0 || m.Height > 250 {
				http.Error(w, "身高应在 1-250cm 之间: "+m.ID, http.StatusBadRequest)
				return
			}
			if m.Sex != "male" && m.Sex != "female" {
				http.Error(w, "性别应为 male 或 female: "+m.ID, http.StatusBadRequest)
				return
			}
		}
		out, _ := json.MarshalIndent(map[string]interface{}{"members": req.Members}, "", "  ")
		if err := os.WriteFile(profilesFile, out, 0644); err != nil {
			http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		logf("成员配置已更新: %d 名成员", len(req.Members))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		_, _ = w.Write([]byte(pageHTML))
	})

	srv := &http.Server{Addr: "0.0.0.0:8099", Handler: mux}
	logf("HTTP 查看页已启动: http://192.168.31.2:8099 (Go版)")
	if err := srv.ListenAndServe(); err != nil {
		logf("HTTP 服务异常: %v", err)
	}
}
