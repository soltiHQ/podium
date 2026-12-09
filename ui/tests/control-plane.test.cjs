const {test}=require('node:test');const assert=require('node:assert/strict');
const fs=require('node:fs');const path=require('node:path');const vm=require('node:vm');

// load runs control-plane.js against the least of a page it needs: the document
// records its listeners, and the EventSources it opens are kept to be fed frames.
function load(){
  const listeners={},sources=[];
  class EventSource{constructor(url){this.url=url;this.closed=false;sources.push(this);}close(){this.closed=true;}}
  class HTMLDetailsElement{}
  const document={body:{},getElementById:()=>null,addEventListener:(type,fn)=>{(listeners[type]=listeners[type]||[]).push(fn);}};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/js/control-plane.js'),'utf8'),{
    document,window:{addEventListener(){}},EventSource,HTMLDetailsElement,MutationObserver:class{observe(){}},TextDecoder,atob,Uint8Array,
  });
  return {listeners,sources,HTMLDetailsElement};
}

// viewer is the "Live logs" of a task row: its details element and the pre the lines go to.
function viewer(HTMLDetailsElement){
  const pre={textContent:'',scrollHeight:0,scrollTop:0,clientHeight:0},status={textContent:''};
  const host={dataset:{streamUrl:'/api/v1/agents/a/tasks/t/logs/stream?task_uid=u'},isConnected:true,querySelector:sel=>sel==='.task-logs-pre'?pre:sel==='.task-logs-state'?status:null};
  const details=Object.assign(new HTMLDetailsElement(),{open:false,querySelector:sel=>sel==='[data-stream-url]'?host:null});
  return {pre,details};
}

test('live logs opened again after a collapse show each stored line once',()=>{
  const {listeners,sources,HTMLDetailsElement}=load();
  const {pre,details}=viewer(HTMLDetailsElement);
  const toggle=open=>{details.open=open;for(const fn of listeners.toggle)fn({target:details});};
  // A new EventSource carries no Last-Event-ID: the stream sends the stored records again.
  const replay=es=>{for(const line of ['one','two'])es.onmessage({data:JSON.stringify({chunk:{line:Buffer.from(line).toString('base64')}})});};
  toggle(true);
  replay(sources[0]);
  assert.equal(pre.textContent,'one\ntwo\n');
  toggle(false);
  assert.ok(sources[0].closed);
  toggle(true);
  assert.equal(sources.length,2);
  replay(sources[1]);
  assert.equal(pre.textContent,'one\ntwo\n');
});
