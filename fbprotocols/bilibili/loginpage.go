package bilibili

const loginPageHTML = `<!DOCTYPE html>
<html lang="zh">
<head>
<meta charset="utf-8">
<title>哔哩哔哩登录 - fedlet</title>
<style>
body{font-family:sans-serif;max-width:600px;margin:48px auto;padding:0 16px;color:#222}
h1{font-size:21px}
h2{font-size:17px}
.card{border:1px solid #ddd;padding:19px;margin:16px 0}
.qrimg{width:220px;height:220px;border:1px solid #eee}
input{padding:8px;width:100%;margin:5px 0;border:1px solid #ccc}
button{padding:9px 22px;border:0;background:#00aeec;color:#fff;margin-top:8px}
button.blue{background:#0d69d5}
#state{font-weight:600}
.err{color:#b00020}
.done{background:#e8f9ee;color:#0a7d33;padding:14px 16px;margin-top:10px;font-weight:600}
.ro{background:#f3f3f3;color:#555}
pre{white-space:pre;word-break:break-all;background:#f6f6f6;padding:10px}
.hint{color:#666;font-size:14px;line-height:1.6}
</style>
</head>
<body>
<h1>哔哩哔哩登录(fedlet bilibili)</h1>
<div class="card">
<p id="state">初始化…</p>
<div id="qrbox" style="display:none">
  <img class="qrimg" id="qr" alt="QR">
  <p>用 <b>哔哩哔哩 App</b> 的「扫一扫」登录;<br>或手机浏览器打开:<pre id="qrl"></pre></p>
</div>
<div id="userbox" style="display:none">登录成功:<b id="user"></b></div>
<div id="donebox" class="done" style="display:none">✓ 已登录成功:<b id="doneuser"></b></div>
<div id="failed" class="err" style="display:none"></div>
</div>
<div class="card">
<h2>密码登录</h2>
<div id="pwform">
  <input id="username" type="text" placeholder="手机号 / 邮箱 / 用户名" autocomplete="username">
  <input id="password" type="password" placeholder="密码" autocomplete="current-password">
  <p class="hint">若触发极验人机验证:请在浏览器打开
  <a href="https://www.bilibili.com" target="_blank" rel="noopener">bilibili.com</a> 完成滑块,
  在下方粘贴验证结果(validate/challenge/seccode)后重试。</p>
  <input id="geetest_validate" type="text" placeholder="validate(如无则留空)">
  <input id="geetest_challenge" type="text" placeholder="challenge(如无则留空)">
  <input id="geetest_seccode" type="text" placeholder="seccode(如无则留空)">
  <button onclick="doPassword()">密码登录</button>
</div>
<p id="pwmsg" class="err" style="display:none;white-space:pre-wrap"></p>
</div>
<div class="card">
<h2>手机号 + 验证码</h2>
<div id="phoneform">
  <input id="sms_phone" type="tel" placeholder="手机号" autocomplete="tel">
  <button onclick="startSmsSlider()">内嵌滑块并自动发送</button>
  <button onclick="doSmsCaptcha()">仅获取极验参数</button>
  <button onclick="doSmsSend()">发送验证码(兜底)</button>
  <p class="hint">推荐点「内嵌滑块并自动发送」:本页内完成滑块,自动取 validate 并自动发送短信。<br>
  若滑块未出现(极验脚本被墙/拦截):请浏览器打开
  <a href="https://www.bilibili.com" target="_blank" rel="noopener">bilibili.com</a> 完成滑块,然后
  把 validate 粘贴到下面输入框,再点「发送验证码(兜底)」。提交参数(只读)会自动显示。</p>
  token: <input id="sms_token" class="ro" readonly placeholder="(未获取)">
  gt: <input id="sms_gt" class="ro" readonly placeholder="(未获取)">
  challenge: <input id="sms_challenge" class="ro" readonly placeholder="(未获取)">
  <div id="sms_gtbox" style="display:none"><div id="sms_geetest"></div></div>
  validate: <input id="sms_validate" type="text" placeholder="粘贴滑块结果 validate(仅兜底用)">
  seccode: <input id="sms_seccode" class="ro" readonly placeholder="validate|jordan(自动)">
  <pre id="smspreview" style="display:none"></pre>
</div>
<div id="smscodeform" style="display:none">
  <input id="sms_code" type="text" placeholder="短信验证码" autocomplete="one-time-code">
  <button onclick="doSmsLogin()">登录</button>
</div>
<p id="smsmsg" class="err" style="display:none;white-space:pre-wrap"></p>
</div>
<div class="card">
<h2>Cookie 登录(从浏览器复制)</h2>
<div class="hint">
<p><b>获取方法:</b></p>
<ol>
<li>电脑浏览器打开 <b>bilibili.com</b> 并登录</li>
<li>F12 打开开发者工具 → <b>Application</b> → <b>Cookies</b> → <code>bilibili.com</code></li>
<li>找到并复制以下字段的值:</li>
</ol>
<p><b>SESSDATA</b>(必填) 登录会话令牌; <b>bili_jct</b>(必填) CSRF 令牌; <b>DedeUserID</b>(可选); <b>DedeUserID__ckMd5</b>(可选)</p>
<ol>
<li>refresh_token:F12 → Console,执行 <code>localStorage.getItem('ac_time_value')</code> 回车,
  复制返回值(双引号内)→ 用于会话续期(可选)</li>
<li>注意:SESSDATA 有效期约 30 天,过期后可再行获取;有 refresh_token 时可自动续期</li>
</ol>
</div>
<div id="cookieform">
  <input id="cookie_sessdata" type="text" placeholder="SESSDATA(必填)" autocomplete="off">
  <input id="cookie_jct" type="text" placeholder="bili_jct(必填)" autocomplete="off">
  <input id="cookie_dedeid" type="text" placeholder="DedeUserID(可选)" autocomplete="off">
  <input id="cookie_ckmd5" type="text" placeholder="DedeUserID__ckMd5(可选)" autocomplete="off">
  <input id="cookie_ft" type="text" placeholder="refresh_token(可选)" autocomplete="off">
  <button class="blue" onclick="cookieLogin()">使用 Cookie 登录</button>
</div>
<p id="cookiemsg" class="err" style="display:none;white-space:pre-wrap"></p>
</div>
<script>
function $(id){return document.getElementById(id);}
function setText(el,t){if(!el)return;el.textContent=t;if(el.innerText!==undefined)el.innerText=t;}
function show(el){if(el)el.style.display='';}
function hide(el){if(el)el.style.display='none';}
function trim(s){return (s||'').replace(/^\s+|\s+$/g,'');}
function ajax(method,url,body,ok,err){
  var xhr=new XMLHttpRequest();
  xhr.open(method,url,true);
  xhr.onreadystatechange=function(){
    if(xhr.readyState!==4)return;
    var j=null; try{ j=JSON.parse(xhr.responseText); }catch(e){}
    if(xhr.status>=200 && xhr.status<300){ ok(j||{}); }
    else { err(j||{error:'HTTP '+xhr.status}); }
  };
  xhr.onerror=function(){ err({error:'network error'}); };
  if(body!==null){ xhr.setRequestHeader('Content-Type','application/json'); xhr.send(JSON.stringify(body)); }
  else { xhr.send(null); }
}
function getJSON(url,ok,err){ ajax('GET',url,null,ok,err); }
function postJSON(url,body,ok,err){ ajax('POST',url,body,ok,err); }
var stage_txt={'idle':'准备二维码…','waiting':'等待扫码…','scanned':'已扫码,确认中…','done':'登录成功','expired':'二维码已过期,请刷新页面','failed':'登录失败'};
var loginDone=false;
var pollTimer=null;
function showLoginSuccess(user){
  loginDone=true;
  if(pollTimer){ clearInterval(pollTimer); pollTimer=null; }
  var ids=['pwform','phoneform','smscodeform','cookieform','qrbox','userbox','failed'];
  for(var i=0;i<ids.length;i++){ hide($(ids[i])); }
  show($('donebox')); setText($('doneuser'), user||'');
  setText($('state'),'登录成功');
}
function poll(){
  if(loginDone){ if(pollTimer){clearInterval(pollTimer); pollTimer=null;} return; }
  getJSON('/api/state', function(s){
    setText($('state'), stage_txt[s.stage]||s.stage||'');
    if(s.qr_code_url){ show($('qrbox')); $('qr').src=s.qr_code_url; setText($('qrl'), s.qr_url||''); }
    if(s.stage==='done'){ showLoginSuccess(s.user||''); return; }
    if(s.stage==='failed'){ show($('failed')); setText($('failed'), s.error||'未知错误'); }
  }, function(){});
}
function doPassword(){
  var username=trim($('username').value);
  var password=$('password').value;
  var validate=trim($('geetest_validate').value);
  var challenge=trim($('geetest_challenge').value);
  var seccode=trim($('geetest_seccode').value);
  var msg=$('pwmsg'); hide(msg);
  if(!username||!password){ show(msg); setText(msg,'请输入用户名和密码'); return; }
  postJSON('/api/password',{username:username,password:password,validate:validate,challenge:challenge,seccode:seccode}, function(j){
    if(j.ok){ showLoginSuccess(j.user||''); }
    else { show(msg); setText(msg,'密码登录失败:\n'+(j.error||'')); }
  }, function(e){ show(msg); setText(msg,'密码登录失败:\n'+((e&&e.error)||'网络错误')); });
}
function doSmsCaptcha(cb){
  var msg=$('smsmsg'); hide(msg);
  postJSON('/api/smscaptcha',{}, function(j){
    $('sms_token').value=j.token||'';
    $('sms_gt').value=j.gt||'';
    $('sms_challenge').value=j.challenge||'';
    if(!j.ok){ show(msg); setText(msg,'获取验证参数失败:\n'+(j.error||'')); }
    if(cb) cb(j);
  }, function(e){ show(msg); setText(msg,'获取验证参数失败:\n'+((e&&e.error)||'网络错误')); if(cb) cb(null); });
}
var GT_LOADERS=[
  'https://static.geetest.com/static/js/gt.0.5.0.js',
  'https://static.geetest.com/static/tools/gt.js'
];
var smsSliderObj=null;
function loadGtScript(idx, done, fail){
  if(typeof window.initGeetest==='function'){ done(); return; }
  if(idx>=GT_LOADERS.length){ fail(new Error('名单内极验 loader 均加载失败')); return; }
  var s=document.createElement('script'); s.src=GT_LOADERS[idx]; s.async=true;
  s.onload=function(){ if(typeof window.initGeetest==='function') done(); else loadGtScript(idx+1,done,fail); };
  s.onerror=function(){ loadGtScript(idx+1,done,fail); };
  document.head.appendChild(s);
}
function startSmsSlider(){
  var msg=$('smsmsg'); hide(msg);
  doSmsCaptcha(function(j){
    var gt=trim($('sms_gt').value);
    var challenge=trim($('sms_challenge').value);
    if(!gt||!challenge){ show(msg); setText(msg,'未取得 gt/challenge,请先点「仅获取极验参数」'); return; }
    show($('sms_gtbox'));
    loadGtScript(0, function(){
      initGeetest({gt:gt,challenge:challenge,product:'bind',lang:'zh-cn',width:'100%',new_captcha:true,https:true,api_server:'api.geetest.com'}, function(obj){
        smsSliderObj=obj;
        smsSliderObj.onReady(function(){ smsSliderObj.verify(); });
        smsSliderObj.onSuccess(function(){
          var p=smsSliderObj.getValidate()||{};
          if(!p.geetest_validate){ show(msg); setText(msg,'滑块通过但未取得 validate,请重试'); return; }
          var seccode=p.geetest_seccode||(p.geetest_validate+'|jordan');
          $('sms_validate').value=p.geetest_validate;
          $('sms_challenge').value=p.geetest_challenge||challenge;
          $('sms_seccode').value=seccode;
          var pre=$('smspreview'); show(pre); setText(pre,'将提交(只读):\nvalidate='+p.geetest_validate+'\nchallenge='+(p.geetest_challenge||challenge)+'\nseccode='+seccode);
          doSmsSend();
        });
      });
    }, function(e){
      hide($('sms_gtbox')); show(msg); setText(msg,'内嵌滑块不可用:\n'+((e&&e.message)||'网络错误')+'\n请按兜底方式:浏览器打开 bilibili.com 完成滑块,把 validate 粘贴到输入框后点「发送验证码(兜底)」。');
    });
  });
}
function doSmsSend(){
  var phone=trim($('sms_phone').value); var msg=$('smsmsg'); hide(msg);
  if(!phone){ show(msg); setText(msg,'请输入手机号'); return; }
  var sms_validate=trim($('sms_validate').value);
  var sms_challenge=trim($('sms_challenge').value);
  var sms_seccode=trim($('sms_seccode').value);
  postJSON('/api/sms',{phone:phone,validate:sms_validate,challenge:sms_challenge,seccode:sms_seccode}, function(j){
    if(j.params||j.need_captcha){ var pre=$('smspreview'); show(pre); setText(pre,'将提交(只读):\n'+(j.params||'')); }
    if(j.token){ $('sms_token').value=j.token; }
    if(j.challenge){ $('sms_challenge').value=j.challenge; }
    if(j.gt){ $('sms_gt').value=j.gt; }
    if(j.ok){ hide($('phoneform')); show($('smscodeform')); hide(msg); }
    else { show(msg); setText(msg,'发送短信失败:\n'+(j.error||'未知错误')); }
  }, function(e){ show(msg); setText(msg,'发送短信失败:\n'+((e&&e.error)||'网络错误')); });
}
function doSmsLogin(){
  var phone=trim($('sms_phone').value);
  var code=trim($('sms_code').value);
  var msg=$('smsmsg'); hide(msg);
  postJSON('/api/smslogin',{phone:phone,code:code}, function(j){
    if(j.ok){ showLoginSuccess(j.user||''); }
    else { show(msg); setText(msg,'短信登录失败:\n'+(j.error||'')); }
  }, function(e){ show(msg); setText(msg,'短信登录失败:\n'+((e&&e.error)||'网络错误')); });
}
function cookieLogin(){
  var SESSDATA=trim($('cookie_sessdata').value);
  var bili_jct=trim($('cookie_jct').value);
  var DedeUserID=trim($('cookie_dedeid').value);
  var DedeUserID__ckMd5=trim($('cookie_ckmd5').value);
  var refresh_token=trim($('cookie_ft').value);
  var msg=$('cookiemsg'); hide(msg);
  if(!SESSDATA||!bili_jct){ show(msg); setText(msg,'SESSDATA 和 bili_jct 为必填项'); return; }
  postJSON('/api/cookie',{SESSDATA:SESSDATA,bili_jct:bili_jct,DedeUserID:DedeUserID,DedeUserID__ckMd5:DedeUserID__ckMd5,refresh_token:refresh_token}, function(j){
    if(j.ok){ showLoginSuccess(j.user||''); }
    else { show(msg); setText(msg,'Cookie 登录失败:\n'+(j.error||'')); }
  }, function(e){ show(msg); setText(msg,'Cookie 登录失败:\n'+((e&&e.error)||'网络错误')); });
}
pollTimer=setInterval(poll,1500);poll();
</script>
</body>
</html>
`
