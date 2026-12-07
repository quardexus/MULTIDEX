// Development-only specimen; does not change the application's stylesheet.
'use strict';
const fs=require('node:fs'),path=require('node:path');
const {chromium}=require(process.env.WAVECUT_PLAYWRIGHT_ROOT||'playwright');
const root=path.resolve(__dirname,'../..'),web=path.join(root,'internal/web/webapp');
const output=path.join(root,'.release-deps/font-build');
const catalog=JSON.parse(fs.readFileSync(path.join(web,'languages.json')));
const escape=text=>String(text).replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('"','&quot;');
(async()=>{
 const browser=await chromium.launch({headless:true});
 try{
  const page=await browser.newPage({viewport:{width:1400,height:1000},deviceScaleFactor:1.5});
  const errors=[];page.on('pageerror',e=>errors.push(e.message));page.on('console',m=>{if(m.type()==='error')errors.push(m.text())});
  await page.route('**/*',route=>{
   const name=new URL(route.request().url()).pathname.slice(1);
   if(name.endsWith('.ttf'))return route.fulfill({contentType:'font/ttf',body:fs.readFileSync(path.join(output,name))});
   const rows=catalog.languages.map(({code,native_name})=>{
    const locale=JSON.parse(fs.readFileSync(path.join(web,'i18n',code+'.json')));
    const text=[locale['home.title'],locale['nav.modules'],locale['nav.settings'],locale['profile.title']].filter(Boolean).join(' · ');
    return `<section><label>${escape(code+' / '+native_name)}</label><div class="display" lang="${code}" ${code==='ar'?'dir="rtl"':''}>${escape(text)}</div><div class="ui" lang="${code}" ${code==='ar'?'dir="rtl"':''}>${escape(text)}</div></section>`;
   }).join('');
   return route.fulfill({contentType:'text/html',body:`<!doctype html><meta charset="utf-8"><style>
    @font-face{font-family:Display;src:url('/orbitron-400.ttf')}@font-face{font-family:UI;src:url('/rajdhani-400.ttf')}
    *{box-sizing:border-box}body{margin:20px;background:#05090d;color:#deecff;font:14px system-ui}main{display:grid;grid-template-columns:1fr 1fr;gap:18px}section{padding:12px;border:1px solid #144553;border-radius:8px;min-width:0}label{color:#8299ae;font:11px monospace}.display{font:22px Display;margin:8px 0}.ui{font:22px UI;color:#00d9e5}header{grid-column:1/-1}.abc{font:26px Display;margin:10px 0}.small{font:14px UI;margin:10px 0}
    </style><main><header><label>MULTIDEX DISPLAY / MULTIDEX UI — 400</label><div class="abc">ABCDEFGHIJKLMNOPQRSTUVWXYZ<br>АБВГДЕЁЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯ ЄІЇҐ<br>абвгдеёжзийклмнопрстуфхцчшщъыьэюя єіїґ</div><div class="small">Настройки · История диалогов · Умная память · Открыть приложение · Подключение</div></header>${rows}</main>`});
  });
  await page.goto('http://fonts.test/');await page.evaluate(()=>document.fonts.ready);
  await page.screenshot({path:path.join(output,'specimen.png'),fullPage:true});
  // The actual instruction pill is 11 px/600. A large regular specimen alone
  // missed mixed hinting, so cover every weight at real small sizes as well.
  for(const dpr of [1,1.25]){
   const small=await browser.newPage({viewport:{width:1120,height:720},deviceScaleFactor:dpr});
   await small.route('**/*',route=>{
    const name=new URL(route.request().url()).pathname.slice(1);
    if(name.endsWith('.woff2'))return route.fulfill({contentType:'font/woff2',body:fs.readFileSync(path.join(web,'assets/fonts',name))});
    return route.fulfill({contentType:'text/html',body:'<!doctype html><meta charset="utf-8"><body></body>'});
   });
   await small.goto('http://small-fonts.test/');
   for(const family of ['rajdhani','orbitron']){
    const weights=family==='rajdhani'?[300,400,500,600,700]:[400,700,900];
    await small.setContent(`<style>${weights.map(w=>`@font-face{font-family:Technical;src:url('/${family}-${w}.woff2');font-weight:${w}}`).join('')}
     body{margin:20px;background:#05090d;color:#dfe9f5;font:13px system-ui}header{color:#8fa5b8;margin-bottom:18px}.grid{display:grid;grid-template-columns:repeat(3,1fr);gap:20px}.sample{font-family:Technical;line-height:1.35}.chip{display:inline-block;padding:5px 11px 3px;border:1px solid #444;border-radius:4px;background:#ffffff0d;color:#e0e0e0;text-transform:uppercase;letter-spacing:0}.label{color:#7296a4;font:11px system-ui;margin-bottom:8px}p{margin:8px 0}</style><header>${family} · ${dpr*100}% · actual 11 px instruction pill and small controls</header><div class="grid">${weights.map(w=>`<section class="sample" style="font-weight:${w}"><div class="label">${w}</div>${[11,12,14,16].map(size=>`<div style="font-size:${size}px"><div class="chip">Загружены инструкции: CREATE</div><p>НАСТРОЙКИ · СТАРТ · УМНАЯ ПАМЯТЬ</p><p>Налаштування · Україна · Ґрунт · ЄІЇ</p><p>Settings · Tiếng Việt · Český · Türkçe</p></div>`).join('')}</section>`).join('')}</div>`);
    await small.evaluate(()=>document.fonts.ready);
    await small.screenshot({path:path.join(output,`small-${family}-${dpr}.png`),fullPage:true});
   }
   await small.close();
  }
  console.log(JSON.stringify({errors,screenshot:path.join(output,'specimen.png')}));
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
