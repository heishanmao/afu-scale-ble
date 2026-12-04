#!/usr/bin/env python3
"""从 measurements.jsonl + profiles.json 生成多人离线 HTML 趋势页。"""
from __future__ import annotations

import json
from pathlib import Path

HERE = Path(__file__).resolve().parent
LOG = HERE / "measurements.jsonl"
PROFILES = HERE / "profiles.json"
OUT = HERE / "measurements-trend.html"


def load_rows() -> list[dict]:
    rows = []
    if LOG.exists():
        for line in LOG.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if line:
                try:
                    rows.append(json.loads(line))
                except json.JSONDecodeError:
                    pass
    rows.sort(key=lambda r: r.get("time", ""))
    return rows


def main() -> None:
    rows = load_rows()
    members = json.loads(PROFILES.read_text(encoding="utf-8")).get("members", []) if PROFILES.exists() else []
    for r in rows:
        r.setdefault("member_id", "me")
        r.setdefault("member_name", next((m["name"] for m in members if m["id"] == "me"), "未分类"))

    payload = {"members": members, "rows": rows}
    embedded = json.dumps(payload, ensure_ascii=False)

    html = """<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>体脂秤数据趋势</title>
<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.1/dist/chart.umd.min.js"></script>
<style>
body{font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;margin:24px;color:#222;background:#fafafa}
h1{font-size:22px;margin-bottom:4px}
.note{color:#888;font-size:12px;margin-bottom:18px}
.cards{display:flex;flex-wrap:wrap;gap:12px;margin-bottom:18px}
.card{background:#fff;border:1px solid #e5e5e5;border-radius:10px;padding:16px;min-width:210px;box-shadow:0 1px 3px rgba(0,0,0,.05)}
.card h2{font-size:15px;margin:0 0 8px}
.card .meta{font-size:12px;color:#777;line-height:1.7}
.card .value{font-size:20px;font-weight:500;margin:6px 0}
.badge{display:inline-block;font-size:11px;background:#fff3cd;color:#856404;padding:2px 6px;border-radius:4px;margin-left:6px}
.panel{background:#fff;border:1px solid #e5e5e5;border-radius:10px;padding:20px;margin-bottom:18px;box-shadow:0 1px 3px rgba(0,0,0,.05)}
.chart{height:280px}
button{font:inherit;font-size:13px;padding:6px 12px;border:1px solid #ccc;background:#fff;border-radius:6px;cursor:pointer;margin-right:6px}
button.active{background:#2563eb;color:#fff;border-color:#2563eb}
table{border-collapse:collapse;width:100%;font-size:13px}
th,td{border-bottom:1px solid #eee;padding:8px;text-align:left}
th{background:#f5f5f5}
dialog{border:1px solid #ddd;border-radius:10px;padding:20px;box-shadow:0 4px 20px rgba(0,0,0,.15)}
dialog label{display:block;font-size:13px;margin:8px 0 4px}
dialog input{font:inherit;font-size:14px;padding:6px 8px;width:100%;box-sizing:border-box}
dialog .row{display:flex;gap:8px;margin-top:16px}
</style></head><body>
<h1>体脂秤数据趋势</h1>
<p class="note" id="summary"></p>
<div class="cards" id="cards"></div>
<div class="panel">
<div id="tabs" style="margin-bottom:12px"></div>
<div class="chart"><canvas id="weightChart"></canvas></div>
</div>
<div class="panel">
<div class="chart"><canvas id="bodyChart"></canvas></div>
</div>
<div class="panel">
<h2 style="font-size:16px">记录明细</h2>
<table><thead><tr><th>时间</th><th>成员</th><th>体重(kg)</th><th>阻抗(Ω)</th><th>体脂率(%)</th><th>肌肉量(kg)</th><th>BMI</th></tr></thead><tbody id="tbody"></tbody></table>
</div>
<p class="note">体脂率/肌肉量由本地 BIA 公式估算，与蚂蚁阿福 App 数值可能有偏差。修改成员资料后历史估算不会重算，需重新测量。</p>

<dialog id="dlg">
<h2 style="font-size:16px;margin-top:0">编辑成员资料</h2>
<form id="frm" method="dialog">
<input type="hidden" id="f-id">
<label>姓名</label><input id="f-name" required>
<label>性别</label><input id="f-sex" placeholder="male / female" required>
<label>出生日期</label><input id="f-birth" placeholder="199109 或 1991-09" required>
<label>身高(cm)</label><input id="f-height" type="number" min="80" max="230" required>
<div class="row"><button value="cancel" id="cancel">取消</button><button value="save" id="save">保存</button></div>
</form></dialog>

<script>
const EMBEDDED = PAYLOAD_PLACEHOLDER;
const STORE_KEY = 'afuScaleProfiles';
let data = JSON.parse(JSON.stringify(EMBEDDED));
try { const saved = localStorage.getItem(STORE_KEY); if (saved) data.members = JSON.parse(saved); } catch(e) {}
let current = 'all';
const colors = ['#2563eb','#dc2626','#16a34a','#9333ea','#ea580c','#0891b2'];
const $ = id => document.getElementById(id);

function saveMembers(){ localStorage.setItem(STORE_KEY, JSON.stringify(data.members)); }
function esc(s){ return String(s).replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c])); }

function renderSummary(){
  $('summary').textContent = '共 ' + data.rows.length + ' 条记录 · ' + data.members.length + ' 位成员 · 数据源：measurements.jsonl';
}
function renderCards(){
  $('cards').innerHTML = data.members.map(m => {
    const mine = data.rows.filter(r => r.member_id === m.id);
    const last = mine[mine.length-1];
    const badge = m.example ? '<span class="badge">示例值，请修改</span>' : '';
    const bf = last && last.body_estimation ? last.body_estimation.body_fat_percent : '-';
    return '<div class="card"><h2>' + esc(m.name) + badge + '</h2>' +
      '<div class="meta">' + esc(m.sex) + ' · ' + esc(m.birth || (m.age+'岁')) + ' · ' + m.height + 'cm · id=' + esc(m.id) + '</div>' +
      '<div class="value">' + (last ? last.weight_kg + ' kg' : '暂无数据') + '</div>' +
      '<div class="meta">' + (last ? esc(last.time) + ' · 体脂 ' + bf + '%' : '尚未测量') + '</div>' +
      '<div style="margin-top:10px"><button data-edit="' + esc(m.id) + '">编辑资料</button><button data-view="' + esc(m.id) + '">只看 TA</button></div></div>';
  }).join('') + '<div class="card"><h2>导出配置</h2><div class="meta">把页面里改好的成员资料写回 profiles.json</div>' +
      '<div style="margin-top:10px"><button onclick="exportProfiles()">复制 profiles.json 内容</button></div></div>';
}
function renderTabs(){
  const opts = [{id:'all',name:'全部成员'}].concat(data.members.map(m=>({id:m.id,name:m.name})));
  $('tabs').innerHTML = opts.map(o => '<button class="' + (o.id===current?'active':'') + '" data-view="' + esc(o.id) + '">' + esc(o.name) + '</button>').join('');
}
function setView(id){ current=id; renderTabs(); renderCharts(); renderTable(); }

let chartW=null, chartB=null;
function renderCharts(){
  const shown = current==='all' ? data.rows : data.rows.filter(r=>r.member_id===current);
  const dates = [...new Set(shown.map(r=>r.time.slice(5,16)))];
  const ids = current==='all' ? data.members.map(m=>m.id) : [current];
  const dsW = ids.map((id,i) => {
    const m = data.members.find(x=>x.id===id) || {};
    return {label:m.name||id, data:shown.filter(r=>r.member_id===id).map(r=>r.weight_kg),
      borderColor:colors[i%colors.length], backgroundColor:colors[i%colors.length]+'22',
      tension:.3, pointRadius:4, spanGaps:true};
  });
  if(chartW) chartW.destroy();
  chartW = new Chart($('weightChart'), {type:'line',
    data:{labels:dates,datasets:dsW},
    options:{responsive:true,maintainAspectRatio:false,plugins:{legend:{position:'bottom'}}}});

  const dsF = ids.map((id,i) => {
    const m = data.members.find(x=>x.id===id) || {};
    return {label:(m.name||id)+' 体脂%', data:shown.filter(r=>r.member_id===id).map(r=>r.body_estimation ? r.body_estimation.body_fat_percent : null),
      borderColor:colors[i%colors.length], tension:.3, pointRadius:4, spanGaps:true, yAxisID:'y'};
  });
  const dsM = ids.map((id,i) => {
    const m = data.members.find(x=>x.id===id) || {};
    return {label:(m.name||id)+' 肌肉kg', data:shown.filter(r=>r.member_id===id).map(r=>r.body_estimation ? r.body_estimation.muscle_mass_kg : null),
      borderColor:colors[i%colors.length], borderDash:[5,4], tension:.3, pointRadius:3, spanGaps:true, yAxisID:'y1'};
  });
  if(chartB) chartB.destroy();
  chartB = new Chart($('bodyChart'), {type:'line',
    data:{labels:dates,datasets:dsF.concat(dsM)},
    options:{responsive:true,maintainAspectRatio:false,
      scales:{y:{type:'linear',position:'left',title:{display:true,text:'体脂率 %'}},
              y1:{type:'linear',position:'right',grid:{drawOnChartArea:false},title:{display:true,text:'肌肉量 kg'}}},
      plugins:{legend:{position:'bottom'}}}});
}
function renderTable(){
  const shown = current==='all' ? data.rows : data.rows.filter(r=>r.member_id===current);
  $('tbody').innerHTML = shown.slice().reverse().map(r => {
    const b = r.body_estimation || {};
    const imp = r.impedance ? r.impedance.join(' / ') : '-';
    return '<tr><td>'+esc(r.time)+'</td><td>'+esc(r.member_name||r.member_id)+'</td><td>'+r.weight_kg+'</td><td>'+esc(imp)+'</td><td>'+(b.body_fat_percent ?? '-')+'</td><td>'+(b.muscle_mass_kg ?? '-')+'</td><td>'+(r.bmi ?? '-')+'</td></tr>';
  }).join('');
}
function openEdit(id){
  const m = data.members.find(x=>x.id===id); if(!m) return;
  $('f-id').value=m.id; $('f-name').value=m.name; $('f-sex').value=m.sex;
  $('f-birth').value=m.birth || (m.age ? String(m.age)+'岁' : ''); $('f-height').value=m.height;
  $('dlg').showModal();
}
$('frm').addEventListener('submit', e => {
  if(e.submitter && e.submitter.value==='save'){
    const m = data.members.find(x=>x.id===$('f-id').value);
    m.name=$('f-name').value; m.sex=$('f-sex').value;
    m.birth=$('f-birth').value; delete m.age; m.height=+$('f-height').value; m.example=false;
    saveMembers(); renderCards(); renderCharts();
  }
});
function exportProfiles(){
  const text = JSON.stringify({members:data.members.map(m=>({id:m.id,name:m.name,sex:m.sex,birth:m.birth||'',height:m.height,address:m.address||''}))}, null, 2);
  navigator.clipboard.writeText(text).then(()=>alert('已复制，粘贴覆盖 profiles.json 即可')).catch(()=>prompt('复制以下内容：', text));
}
document.addEventListener('click', function(e){
  const edit = e.target.getAttribute('data-edit'); if(edit){ openEdit(edit); return; }
  const view = e.target.getAttribute('data-view'); if(view){ setView(view); }
});
renderSummary(); renderCards(); renderTabs(); renderCharts(); renderTable();
</script></body></html>
"""
    OUT.write_text(html.replace("PAYLOAD_PLACEHOLDER", embedded), encoding="utf-8")
    print(f"已生成: {OUT}  ({len(rows)} 条记录, {len(members)} 位成员)")


if __name__ == "__main__":
    main()
