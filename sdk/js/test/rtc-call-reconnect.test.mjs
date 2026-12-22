import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import { build } from "esbuild";

// Bundle the production SDK so these tests drive RtcCall's real reconnect
// logic with a fake socket, a fake media connection and mocked timers.
const bundle = await build({entryPoints:[new URL('../src/rtc.ts',import.meta.url).pathname],bundle:true,format:'esm',write:false});
const { RtcCall } = await import(`data:text/javascript;base64,${Buffer.from(bundle.outputFiles[0].text).toString('base64')}`);
const originals = new Map(['window','WebSocket','RTCPeerConnection'].map(key=>[key,Object.getOwnPropertyDescriptor(globalThis,key)]));

let sockets, pcs, micTrack, onSocket;
const flush = () => new Promise(resolve => setImmediate(resolve));

beforeEach(t => {
 sockets=[]; pcs=[]; onSocket=null;
 t.mock.timers.enable({ apis: ['setTimeout','setInterval','Date'] });
 globalThis.window={isSecureContext:true};
 globalThis.WebSocket=class {
  static OPEN=1;
  readyState=0;
  sent=[];
  constructor(url){
   this.url=url; this.openedAt=Date.now(); sockets.push(this);
   queueMicrotask(()=>{
    if(this.readyState!==0)return;
    this.readyState=1; this.onopen?.();
    onSocket?.(this);
   });
  }
  send(message){this.sent.push(JSON.parse(message));}
  close(){if(this.readyState===3)return;this.readyState=3;this.onclose?.();}
 };
 globalThis.RTCPeerConnection=class {
  connectionState='new';
  closes=0;
  failRemote=null;
  answers=0;
  constructor(){pcs.push(this);}
  addTrack(){}
  getTransceivers(){return [];}
  async setRemoteDescription(){if(this.failRemote)throw this.failRemote;}
  async createAnswer(){this.answers++;return {type:'answer',sdp:`answer-${this.answers}`};}
  async setLocalDescription(){}
  async addIceCandidate(){}
  close(){this.closes++;this.connectionState='closed';}
 };
 micTrack={kind:'audio',enabled:true,readyState:'live',stop(){this.readyState='ended';}};
});
afterEach(()=>{
 for(const [key,descriptor] of originals){if(descriptor)Object.defineProperty(globalThis,key,descriptor);else delete globalThis[key];}
});

const receive=(socket,message)=>socket.onmessage({data:JSON.stringify(message)});
const tick=async ms=>{for(let i=0;i<ms;i+=100){globalThis.__t.mock.timers.tick(100);await flush();}};
function newCall(t,opts={}){
 globalThis.__t=t;
 const mic={getTracks:()=>[micTrack],getAudioTracks:()=>[micTrack]};
 const call=new RtcCall({gatewayUrl:'https://test.invalid',room:'r1',token:'static',mic,...opts});
 const events=[];
 for(const type of ['connecting','connected','reconnecting','ended','peer-joined','peer-left','error'])call.on(type,e=>events.push(e));
 return {call,events};
}
const types=events=>events.map(e=>e.type);

// connect drives join() to joined with session token s1 and a connected media
// connection, as a live call looks before its socket drops.
async function connect(call){
 await call.join();
 await flush();
 receive(sockets[0],{type:'joined',session_token:'s1'});
 const pc=pcs[0];
 pc.connectionState='connected';
 pc.onconnectionstatechange?.();
 return pc;
}

test('a dropped socket keeps the media connection',async t=>{
 const {call,events}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 assert.ok(types(events).includes('reconnecting'));
 assert.equal(pc.closes,0);
 assert.equal(micTrack.readyState,'live');
 await tick(500);
 assert.equal(sockets.length,2);
 assert.equal(sockets[1].openedAt,500);
 const join=sockets[1].sent[0];
 assert.equal(join.type,'join');
 assert.equal(join.room,'r1');
 assert.equal(join.session_token,'s1');
 assert.equal(join.resume_media,true);
 call.hangup();
});

test('media_kept resumes without a new connection',async t=>{
 const {call,events}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 await tick(500);
 events.length=0;
 receive(sockets[1],{type:'joined',session_token:'s1',media_kept:true});
 assert.deepEqual(types(events),['connected']);
 assert.equal(pcs.length,1);
 assert.equal(pcs[0],pc);
 assert.equal(pc.closes,0);
 // Reconnect state is cleared: a later drop starts a fresh 500 ms retry.
 sockets[1].close();
 await tick(500);
 assert.equal(sockets.length,3);
 call.hangup();
});

test('an offer on the kept connection is answered on the new socket',async t=>{
 const {call}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 await tick(500);
 receive(sockets[1],{type:'joined',session_token:'s1',media_kept:true});
 await receive(sockets[1],{type:'offer',sdp:'v=0'});
 assert.equal(pcs.length,1);
 assert.deepEqual(sockets[1].sent.at(-1),{type:'answer',sdp:'answer-1'});
 assert.equal(pc.closes,0);
 call.hangup();
});

test('a re-sent offer the kept connection rejects does not end the call',async t=>{
 const {call,events}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 await tick(500);
 receive(sockets[1],{type:'joined',session_token:'s1',media_kept:true});
 pc.failRemote=Object.assign(new Error('wrong signaling state'),{name:'InvalidStateError'});
 events.length=0;
 await receive(sockets[1],{type:'offer',sdp:'v=0'});
 assert.equal(pc.closes,0);
 assert.ok(!types(events).includes('ended'));
 const errors=events.filter(e=>e.type==='error');
 assert.equal(errors.length,1);
 assert.match(errors[0].error.message,/wrong signaling state/);
 assert.ok(!sockets[1].sent.some(m=>m.type==='answer'));
 // The connection still takes the next offer.
 pc.failRemote=null;
 await receive(sockets[1],{type:'offer',sdp:'v=0'});
 assert.equal(sockets[1].sent.at(-1).type,'answer');
 assert.equal(micTrack.readyState,'live');
 call.hangup();
});

test('no media_kept falls back to a fresh connection',async t=>{
 const {call}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 await tick(500);
 receive(sockets[1],{type:'joined',session_token:'s1'});
 assert.equal(pc.closes,1);
 await receive(sockets[1],{type:'offer',sdp:'v=0'});
 assert.equal(pcs.length,2);
 assert.notEqual(pcs[1],pc);
 assert.equal(pcs[1].answers,1);
 assert.equal(sockets[1].sent.at(-1).type,'answer');
 assert.equal(micTrack.readyState,'live');
 call.hangup();
});

test('a dead media connection does not claim resume_media',async t=>{
 const {call}=newCall(t);
 const pc=await connect(call);
 pc.connectionState='failed';
 sockets[0].close();
 await tick(500);
 const join=sockets[1].sent[0];
 assert.equal(join.session_token,'s1');
 assert.equal(join.resume_media,undefined);
 call.hangup();
});

test('retries span the window',async t=>{
 const {call,events}=newCall(t);
 await connect(call);
 onSocket=ws=>ws.close();
 sockets[0].close();
 await tick(27900);
 assert.ok(!types(events).includes('ended'));
 await tick(200);
 assert.deepEqual(sockets.slice(1).map(s=>s.openedAt),[500,1500,3500,7500,11500,15500,19500,23500,27500]);
 const ended=events.filter(e=>e.type==='ended');
 assert.equal(ended.length,1);
 assert.equal(ended[0].reason,'disconnected');
 assert.equal(micTrack.readyState,'ended');
 const count=sockets.length;
 await tick(10000);
 assert.equal(sockets.length,count);
});

test('a failing getToken reuses the last token',async t=>{
 let calls=0;
 const {call}=newCall(t,{getToken:async()=>{if(++calls===1)return 't1';throw new Error('mint failed');}});
 await connect(call);
 sockets[0].close();
 await tick(500);
 assert.equal(calls,2);
 assert.equal(sockets.length,2);
 assert.match(sockets[1].url,/token=t1$/);
 call.hangup();
});

test('an error while reconnecting ends the call',async t=>{
 const {call,events}=newCall(t);
 const pc=await connect(call);
 sockets[0].close();
 await tick(500);
 receive(sockets[1],{type:'error',reason:'call ended'});
 const ended=events.filter(e=>e.type==='ended');
 assert.equal(ended.length,1);
 assert.equal(ended[0].reason,'call ended');
 assert.equal(pc.closes,1);
 assert.equal(micTrack.readyState,'ended');
 await tick(30000);
 assert.equal(sockets.length,2);
});

test('an error outside a reconnect keeps today\'s behaviour',async t=>{
 const {call,events}=newCall(t);
 const pc=await connect(call);
 receive(sockets[0],{type:'error',reason:'transfer refused'});
 assert.deepEqual(types(events).filter(x=>x==='error'||x==='ended'),['error']);
 assert.equal(pc.closes,0);
 call.hangup();
});

test('hangup while reconnecting stops retrying',async t=>{
 const {call,events}=newCall(t);
 await connect(call);
 sockets[0].close();
 call.hangup();
 await tick(30000);
 assert.equal(sockets.length,1);
 assert.equal(micTrack.readyState,'ended');
 assert.equal(events.filter(e=>e.type==='ended').length,1);
});

for(const [label,joined] of [['media_kept',{media_kept:true}],['no media_kept',{}]]){
 test(`peers the gateway does not re-announce after a rejoin do not end the call (${label})`,async t=>{
  const {call,events}=newCall(t);
  await connect(call);
  receive(sockets[0],{type:'peer-joined',participant_id:'p1'});
  sockets[0].close();
  await tick(500);
  events.length=0;
  receive(sockets[1],{type:'joined',session_token:'s1',...joined});
  await tick(30000);
  assert.ok(!types(events).includes('peer-left'));
  assert.ok(!types(events).includes('ended'));
  assert.ok(!sockets[1].sent.some(m=>m.type==='bye'));
  // A live peer-left still ends the call, as before.
  receive(sockets[1],{type:'peer-left',participant_id:'p1'});
  assert.deepEqual(types(events).filter(x=>x==='peer-left'||x==='ended'),['peer-left','ended']);
  assert.ok(sockets[1].sent.some(m=>m.type==='bye'));
 });
}

for(const [label,joined] of [['media_kept',{media_kept:true}],['no media_kept',{}]]){
 test(`a rejoin that keeps the participant id continues the call (${label})`,async t=>{
  const {call,events}=newCall(t);
  await call.join();
  await flush();
  receive(sockets[0],{type:'joined',session_token:'s1',participant_id:'me'});
  pcs[0].connectionState='connected';
  sockets[0].close();
  await tick(500);
  events.length=0;
  receive(sockets[1],{type:'joined',session_token:'s1',participant_id:'me',...joined});
  assert.ok(!types(events).includes('ended'));
  assert.ok(!sockets[1].sent.some(m=>m.type==='bye'));
  assert.equal(micTrack.readyState,'live');
  call.hangup();
 });
}

test('a rejoin into a different participant ends the call',async t=>{
 const {call,events}=newCall(t);
 await call.join();
 await flush();
 receive(sockets[0],{type:'joined',session_token:'s1',participant_id:'me'});
 // Not connected: no resume_media, so a gateway whose call is gone admits a fresh join.
 pcs[0].connectionState='failed';
 sockets[0].close();
 await tick(500);
 events.length=0;
 receive(sockets[1],{type:'joined',session_token:'s2',participant_id:'someone-new'});
 assert.ok(sockets[1].sent.some(m=>m.type==='bye'));
 const ended=events.filter(e=>e.type==='ended');
 assert.equal(ended.length,1);
 assert.equal(ended[0].reason,'call ended');
 // No new media connection, and the socket is closed so no offer can build one.
 assert.equal(pcs.length,1);
 assert.equal(sockets[1].readyState,3);
 await tick(30000);
 assert.equal(pcs.length,1);
 assert.equal(sockets.length,2);
 assert.equal(micTrack.readyState,'ended');
});

test('reconnectAttempts 0 disables it',async t=>{
 const {call,events}=newCall(t,{reconnectAttempts:0});
 await connect(call);
 sockets[0].close();
 const ended=events.filter(e=>e.type==='ended');
 assert.equal(ended.length,1);
 assert.equal(ended[0].reason,'disconnected');
 assert.ok(!types(events).includes('reconnecting'));
 await tick(30000);
 assert.equal(sockets.length,1);
});
