const {test}=require('node:test');const assert=require('node:assert/strict');
const fs=require('node:fs');const path=require('node:path');const vm=require('node:vm');

// load runs control-plane.js against the least of a page it needs: the document
// records its listeners, the EventSources it opens are kept to be fed frames, and
// the animation frames it asks for wait until the test draws them.
function load(){
  const listeners={},sources=[],pending=new Map();let next=0;
  class EventSource{constructor(url){this.url=url;this.closed=false;sources.push(this);}close(){this.closed=true;}}
  class HTMLDetailsElement{}
  const document={body:{},getElementById:()=>null,addEventListener:(type,fn)=>{(listeners[type]=listeners[type]||[]).push(fn);}};
  const requestAnimationFrame=fn=>{pending.set(++next,fn);return next;};
  const cancelAnimationFrame=id=>{pending.delete(id);};
  // draw runs the animation frames asked for so far, as the browser's next frame does.
  const draw=()=>{const due=Array.from(pending.values());pending.clear();for(const fn of due)fn();return due.length;};
  vm.runInNewContext(fs.readFileSync(path.join(__dirname,'../static/js/control-plane.js'),'utf8'),{
    document,window:{addEventListener(){}},EventSource,HTMLDetailsElement,MutationObserver:class{observe(){}},TextDecoder,atob,Uint8Array,
    requestAnimationFrame,cancelAnimationFrame,
  });
  return {listeners,sources,HTMLDetailsElement,draw,pending};
}

// viewer is the "Live logs" of a task row: its details element and the pre the
// lines go to, which counts the writes of its text and the reads of its height.
function viewer(HTMLDetailsElement){
  let text='';
  const pre={writes:0,heightReads:0,scrollTop:0,clientHeight:0,
    get textContent(){return text;},set textContent(v){this.writes++;text=v;},
    get scrollHeight(){this.heightReads++;return 0;}};
  const status={textContent:''};
  const host={dataset:{streamUrl:'/api/v1/agents/a/tasks/t/logs/stream?task_uid=u'},isConnected:true,querySelector:sel=>sel==='.task-logs-pre'?pre:sel==='.task-logs-state'?status:null};
  const details=Object.assign(new HTMLDetailsElement(),{open:false,querySelector:sel=>sel==='[data-stream-url]'?host:null});
  return {pre,details};
}

// opened is a page with its viewer, opened: send feeds a line to its stream.
function opened(){
  const page=load();
  const {pre,details}=viewer(page.HTMLDetailsElement);
  const toggle=open=>{details.open=open;for(const fn of page.listeners.toggle)fn({target:details});};
  toggle(true);
  const send=(line,es=page.sources[page.sources.length-1])=>es.onmessage({data:JSON.stringify({chunk:{line:Buffer.from(line).toString('base64')}})});
  return {...page,pre,toggle,send};
}

const marker='[older output removed; browser retains at most 256 KiB]\n';

// numbers returns the numbers of the lines of text that match pattern, a line
// number of six digits and its filler, in order.
function numbers(text,pattern){
  return text.split('\n').filter(l=>pattern.test(l)).map(l=>Number(l.slice(0,6)));
}

test('live logs opened again after a collapse show each stored line once',()=>{
  const {sources,pre,toggle,send,draw}=opened();
  // A new EventSource carries no Last-Event-ID: the stream sends the stored records again.
  const replay=es=>{for(const line of ['one','two'])send(line,es);};
  replay(sources[0]);
  draw();
  assert.equal(pre.textContent,'one\ntwo\n');
  toggle(false);
  assert.ok(sources[0].closed);
  toggle(true);
  assert.equal(sources.length,2);
  replay(sources[1]);
  draw();
  assert.equal(pre.textContent,'one\ntwo\n');
});

test('a burst of lines is drawn once, in the next animation frame',()=>{
  const {pre,send,draw}=opened();
  const writes=pre.writes,lines=[];
  for(let i=0;i<1000;i++){lines.push('line '+i);send('line '+i);}
  assert.equal(pre.writes,writes,'the text was written before the frame');
  assert.equal(pre.heightReads,0,'the height was read before the frame');
  assert.equal(draw(),1);
  assert.equal(pre.writes,writes+1);
  // Once to tell whether the viewer follows the end, once to scroll to it.
  assert.ok(pre.heightReads<=2,'the height was read '+pre.heightReads+' times');
  assert.equal(pre.textContent,lines.join('\n')+'\n');
  assert.equal(draw(),0,'a frame was asked for with nothing new');
});

test('the viewer keeps the last 256 KiB, the newest lines in order',()=>{
  const {pre,send,draw}=opened();
  const line=i=>String(i).padStart(6,'0')+'x'.repeat(1017);
  for(let i=0;i<200;i++)send(line(i));
  draw();
  for(let i=200;i<400;i++)send(line(i));
  draw();
  const text=pre.textContent;
  assert.ok(text.length<=262144,'the viewer holds '+text.length+' characters');
  assert.ok(text.startsWith(marker));
  assert.ok(text.endsWith(line(399)+'\n'));
  const shown=numbers(text,/^\d{6}x/);
  assert.ok(shown.length>200,'the viewer shows '+shown.length+' lines');
  assert.deepEqual(shown,Array.from({length:shown.length},(_,k)=>400-shown.length+k));
});

test('lines past 256 KiB that wait for a frame drop the oldest, and the text before them',()=>{
  const {pre,send,draw}=opened();
  send('before the burst');
  draw();
  const line=i=>String(i).padStart(6,'0')+'y'.repeat(1017);
  for(let i=0;i<2048;i++)send(line(i));
  draw();
  const text=pre.textContent;
  assert.ok(text.length<=262144,'the viewer holds '+text.length+' characters');
  assert.ok(text.startsWith(marker));
  assert.ok(!text.includes('before the burst'));
  assert.ok(text.endsWith(line(2047)+'\n'));
  const shown=numbers(text,/^\d{6}y/);
  assert.ok(shown.length>200,'the viewer shows '+shown.length+' lines');
  assert.deepEqual(shown,Array.from({length:shown.length},(_,k)=>2048-shown.length+k));
});

test('a viewer collapsed before its frame draws nothing more',()=>{
  const {pre,toggle,send,draw,pending}=opened();
  const writes=pre.writes;
  send('late');
  toggle(false);
  assert.equal(pending.size,0,'the frame was not cancelled');
  draw();
  assert.equal(pre.writes,writes);
  assert.equal(pre.textContent,'');
});
