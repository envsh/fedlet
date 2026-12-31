(function () {
  var PAGES = [
    { path: '/fedlet/index',  label: 'Bridge' },
    { path: '/p2pin/index',   label: 'p2put'  },
    { path: '/fedlet/config', label: 'Config' },
    { path: '/fedlet/sysinfo', label: 'Sysinfo' },
    { path: '/fedlet/adbd', label: 'ADBd' },
    { path: '/fedlet/aryterlink', label: 'AryterLink' },
    { path: '/fedlet/plainapp', label: 'PlainApp' },
    { path: '/fedlet/unicntv', label: 'Unicntv' },
    { path: '/fedlet/fedchat', label: 'FedChat' },
  ];
  var css =
    '#fedlet-nav{display:block;margin:0 0 20px}' +
    '.fedlet-tab{display:inline-block;margin-right:6px;font-size:13px;color:#8b949e;text-decoration:none;padding:4px 12px;border:1px solid #30363d;border-radius:6px}' +
    '.fedlet-tab:hover{color:#58a6ff;border-color:#58a6ff}' +
    '.fedlet-tab.active{color:#58a6ff;border-color:#1f6feb;background:#161b22}';
  var st = document.createElement('style');
  st.textContent = css;
  document.head.appendChild(st);
  var host = document.getElementById('fedlet-nav');
  if (!host) return;
  var here = location.pathname.replace(/\/$/, '');
  for (var i = 0; i < PAGES.length; i++) {
    var p = PAGES[i];
    var a = document.createElement('a');
    a.className = 'fedlet-tab' + (here === p.path ? ' active' : '');
    a.href = p.path;
    a.textContent = p.label;
    host.appendChild(a);
  }
})();
