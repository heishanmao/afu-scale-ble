package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
)

const pageHTML = `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<title>体脂秤实时数据 · R28S · Go版</title>
<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.1/dist/chart.umd.min.js"></script>
<style>body{font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;margin:20px;color:#222;background:#fafafa}
h1{font-size:20px}.note{color:#888;font-size:12px}.card{background:#fff;border:1px solid #e5e5e5;border-radius:10px;padding:16px;margin-bottom:14px}
.badge{display:inline-block;padding:3px 9px;margin-left:6px;border-radius:10px;background:#eef4ff;color:#2563eb;font-size:12px;font-weight:500}
.badge.low{background:#fdecec;color:#c62828}
table{border-collapse:collapse;width:100%;font-size:13px}th,td{border-bottom:1px solid #eee;padding:7px;text-align:left}th{background:#f5f5f5}
.chart{height:260px}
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
</style></head><body>
<h1>体脂秤实时数据</h1><p class="note">R28S 常驻监听 · Go 版 · 踩一下秤即自动记录 · <a href="/api/data">原始数据</a> · <span style="color:#aaa">Go v3 含电量显示</span></p>
<div class="card"><div class="chart"><canvas id="c"></canvas></div><div style="margin-top:8px">秤电量：<span id="battery" class="badge">--</span><span class="note" id="batNote"></span></div></div>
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
let chart=null, lastTime=null, timer=null;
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
 const rows=d.rows.slice().reverse();
 rows.forEach((x,i)=>{
   let prev=null;
   for(let j=i+1;j<rows.length;j++){ if(rows[j].member_id===x.member_id){prev=rows[j];break;} }
   x.weight_delta = prev? Math.round((x.weight_kg-prev.weight_kg)*100)/100 : null;
 });
 document.getElementById('tb').innerHTML=rows.map(x=>{const b=x.body_estimation||{};
  const dl=(x.weight_delta===null||x.weight_delta===undefined)?'-':((x.weight_delta>0?'+':'')+x.weight_delta.toFixed(2));
  const bat=(x.battery===undefined||x.battery===null)?'-':x.battery+'%';
  return '<tr><td>'+x.time+'</td><td>'+(x.member_name||'')+'</td><td>'+x.weight_kg+'</td><td>'+dl+'</td><td>'+((x.impedance||[]).join('/')||'-')+'</td><td>'+(b.body_fat_percent??'-')+'</td><td>'+(x.bmi??'-')+'</td><td>'+bat+'</td></tr>';}).join('');
 // 顶部电量徽章：取最新一条有电量的记录
 const batRow=rows.find(x=>x.battery!==undefined&&x.battery!==null);
 if(batRow){
  const el=document.getElementById('battery');
  el.textContent=batRow.battery+'%';
  el.className='badge'+(batRow.battery<20?' low':'');
  document.getElementById('batNote').textContent='（'+batRow.time+' 读数）';
 }
 const labels=rows.map(x=>x.time.slice(5,16));
 if(chart)chart.destroy();
 chart=new Chart(document.getElementById('c'),{type:'line',data:{labels,datasets:[{label:'体重 kg',data:rows.map(x=>x.weight_kg),borderColor:'#2563eb',tension:.3,pointRadius:4}]},
  options:{responsive:true,maintainAspectRatio:false,plugins:{legend:{position:'bottom'}}}});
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
  '<td><input value="'+(m.address||'')+'" data-f="address" placeholder="AA:BB:CC:DD:EE:FF"></td>'+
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
	rows := []map[string]interface{}{}
	f, err := os.Open(logFile)
	if err != nil {
		return rows
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err == nil {
			rows = append(rows, rec)
		}
	}
	return rows
}

func startHTTP() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"members": loadMembers(),
			"rows":    readRows(),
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
	logf("HTTP 查看页已启动: http://<router-ip>:8099 (Go版)")
	if err := srv.ListenAndServe(); err != nil {
		logf("HTTP 服务异常: %v", err)
	}
}
