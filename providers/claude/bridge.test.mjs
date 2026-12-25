import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

test("finite background completion announces the next continuation turn", { timeout: 10000 }, async () => {
  // Replace only the SDK boundary. No model credentials or inference are needed.
  const fixture = `
    export function query({prompt,options}) {
      if("settingSources" in options||"strictMcpConfig" in options||"skills" in options||"permissionMode" in options)throw Error("native settings were overridden");
      const run = (async function* () {
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        let turn = 0;
        for await (const message of prompt) {
          turn++;
          if (turn === 1) {
            yield {type:"system",subtype:"task_started",task_id:"background"};
            yield {type:"result",structured_output:{status:"incomplete",summary:"continue",evidence:"fixture",retained_background:false}};
            yield {type:"system",subtype:"task_notification",task_id:"background",status:"completed"};
          } else {
            yield {type:"result",structured_output:{status:"completed",summary:"verified",evidence:"fixture",retained_background:false}};
          }
        }
      })();
      run.close=()=>{};
      return run;
    }
  `;
  const loader = `
    import {registerHooks} from "node:module";
    registerHooks({resolve(specifier,context,next) {
      if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};
      return next(specifier,context);
    }});
  `;
  const bridge = fileURLToPath(new URL("./bridge.mjs", import.meta.url));
  const child = spawn(process.execPath, ["--import", "data:text/javascript," + encodeURIComponent(loader), bridge, "run"]);
  let stdout="",stderr="";
  child.stdout.on("data",chunk=>stdout+=chunk);
  child.stderr.on("data",chunk=>stderr+=chunk);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  try {
    const [code] = await once(child,"close");
    assert.equal(code,0,stderr);
    const events=stdout.trim().split("\n").map(JSON.parse);
    const kinds=events.map(e=>e.kind);
    const finished=kinds.indexOf("thread.background_finished");
    const following=kinds.indexOf("turn.started");
    const completed=kinds.indexOf("thread.execution.completed");
    assert.ok(finished>=0 && following>finished && completed>following,kinds.join(","));
    assert.ok(events[following].turn_id);
  } finally { child.kill(); }
});

test("execution interruption discards locally queued steering", { timeout: 10000 }, async () => {
  const fixture = `
    export function query({prompt}) {
      let stop;
      const run=(async function*(){
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        let count=0;
        for await(const message of prompt){
          if(++count>1)throw Error("queued work executed after interrupt");
          yield {type:"assistant",message:{content:[{type:"text",text:"ready"}]}};
          await new Promise(resolve=>stop=resolve);
          yield {type:"result",queued_turn_count:1,structured_output:{status:"incomplete",summary:"stopped",evidence:"fixture",retained_background:false}};
        }
      })();
      run.interrupt=async()=>{stop?.();return {still_queued:[]};};
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="",sent=false;
  child.stdout.on("data",b=>{
    stdout+=b;
    if(!sent&&stdout.includes('"text":"ready"')){
      sent=true;
      child.stdin.write(JSON.stringify({type:"steer",prompt:"must not execute"})+"\n"+JSON.stringify({type:"interrupt",scope:"execution"})+"\n");
    }
  });
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr);
    const kinds=stdout.trim().split("\n").map(JSON.parse).map(e=>e.kind);
    assert.ok(kinds.includes("thread.execution.interrupted"),kinds.join(","));
    assert.ok(!kinds.includes("turn.started")&&!kinds.includes("thread.execution.blocked"),kinds.join(","));
  }finally{child.kill();}
});

test("deferred tool reports blocker but retains interruptible background", { timeout: 10000 }, async () => {
  const fixture=`
    export function query({prompt}){
      let stop;
      const run=(async function*(){
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        for await(const message of prompt){
          yield {type:"system",subtype:"task_started",task_id:"retained"};
          yield {type:"result",stop_reason:"tool_deferred"};
          await new Promise(resolve=>stop=resolve);
          yield {type:"system",subtype:"task_notification",task_id:"retained",status:"stopped"};
        }
      })();
      run.interrupt=async()=>{};
      run.stopTask=async(id)=>{if(id!=="retained")throw Error("wrong task");stop?.();};
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="",sent=false;
  child.stdout.on("data",b=>{
    stdout+=b;
    if(!sent&&stdout.includes("thread.execution.blocked")){
      sent=true;
      child.stdin.write(JSON.stringify({type:"interrupt",scope:"execution"})+"\n");
    }
  });
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr);
    const kinds=stdout.trim().split("\n").map(JSON.parse).map(e=>e.kind);
    assert.ok(sent&&kinds.indexOf("thread.background_active")<kinds.indexOf("thread.execution.blocked")&&kinds.indexOf("thread.background_finished")>kinds.indexOf("thread.execution.blocked"),kinds.join(","));
    assert.equal(kinds.filter(k=>k==="thread.execution.blocked").length,1);
  }finally{child.kill();}
});

test("failed background output cannot reuse a premature success report", {timeout:10000}, async()=>{
  const fixture=`
    export function query({prompt,options}){
      if("settingSources" in options||"strictMcpConfig" in options||"skills" in options||"permissionMode" in options)throw Error("native settings were overridden");
      const run=(async function*(){
        let count=0;
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        for await(const message of prompt){
          count++;
          yield {type:"system",subtype:"task_started",task_id:"build-"+count,run_id:"1"};
          yield {type:"result",structured_output:{status:"completed",summary:"premature success",evidence:"fixture",retained_background:false}};
          if(count===2&&!message.message.content[0].text.includes("failed"))throw Error("failure details missing from recovery prompt");
          yield {type:"system",subtype:"task_notification",task_id:"build-"+count,run_id:"1",status:"failed",summary:"build failed"};
        }
      })();
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="";
  child.stdout.on("data",b=>stdout+=b);
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr);
    const events=stdout.trim().split("\n").map(JSON.parse);
    const kinds=events.map(e=>e.kind);
    assert.ok(kinds.includes("turn.started")&&kinds.includes("thread.execution.failed")&&!kinds.includes("thread.execution.completed"),kinds.join(","));
    assert.match(events.find(e=>e.kind==="thread.execution.failed").data.reason,/build failed/);
  }finally{child.kill();}
});

test("a retained service failure is reported after initial readiness", {timeout:10000},async()=>{
  const fixture=`
    export function query({prompt}){
      const run=(async function*(){
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        for await(const message of prompt){
          yield {type:"system",subtype:"background_tasks_changed",tasks:[{task_id:"server",run_id:"1"}]};
          yield {type:"result",structured_output:{status:"completed",summary:"service ready",evidence:"verified readiness",retained_background:true}};
          yield {type:"system",subtype:"task_notification",task_id:"server",run_id:"1",status:"failed",summary:"service exited"};
          yield {type:"system",subtype:"background_tasks_changed",tasks:[]};
        }
      })();
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="";
  child.stdout.on("data",b=>stdout+=b);
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr);
    const events=stdout.trim().split("\n").map(JSON.parse);
    const kinds=events.map(e=>e.kind);
    assert.ok(kinds.indexOf("thread.execution.completed")>=0&&kinds.indexOf("thread.background_failed")>kinds.indexOf("thread.execution.completed")&&kinds.indexOf("thread.background_finished")>kinds.indexOf("thread.background_failed"),kinds.join(","));
    assert.match(events.find(e=>e.kind==="thread.background_failed").data.reason,/service exited/);
  }finally{child.kill();}
});

test("queued steering runs before retained-service completion", {timeout:10000},async()=>{
  const fixture=`
    export function query({prompt}){
      const run=(async function*(){
        let turn=0;
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        for await(const message of prompt){
          turn++;
          if(turn===1){
            yield {type:"assistant",message:{content:[{type:"text",text:"ready for steering"}]}};
            await new Promise(resolve=>setTimeout(resolve,100));
            yield {type:"system",subtype:"task_started",task_id:"service"};
            yield {type:"result",structured_output:{status:"completed",summary:"old readiness",evidence:"fixture",retained_background:true}};
          }else{
            if(message.message.content[0].text!=="verify updated service")throw Error("lost queued steering");
            yield {type:"result",structured_output:{status:"completed",summary:"verified updated service",evidence:"fixture",retained_background:true}};
            yield {type:"system",subtype:"task_notification",task_id:"service",status:"completed"};
          }
        }
      })();
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="",sent=false;
  child.stdout.on("data",b=>{
    stdout+=b;
    if(!sent&&stdout.includes("ready for steering")){
      sent=true;
      child.stdin.write(JSON.stringify({type:"steer",prompt:"verify updated service"})+"\n");
    }
  });
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  const timer=setTimeout(()=>child.kill(),5000);
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr+"\n"+stdout);
    const events=stdout.trim().split("\n").map(JSON.parse);
    const kinds=events.map(e=>e.kind);
    assert.ok(sent&&kinds.indexOf("turn.started")>=0&&kinds.indexOf("thread.execution.completed")>kinds.indexOf("turn.started")&&kinds.indexOf("thread.background_finished")>kinds.indexOf("thread.execution.completed"),kinds.join(","));
    const outcomes=events.filter(e=>e.kind==="thread.execution.completed");
    assert.equal(outcomes.length,1);
    assert.match(outcomes[0].data.result,/verified updated service/);
  }finally{clearTimeout(timer);child.kill();}
});

test("background failure reconciliation does not wait for an intentional service to stop",{timeout:10000},async()=>{
  const fixture=`
    export function query({prompt}){
      const run=(async function*(){
        let turn=0;
        yield {type:"system",subtype:"init",session_id:"native",model:"fixture"};
        for await(const message of prompt){
          if(++turn===1){
            yield {type:"system",subtype:"task_started",task_id:"service"};
            yield {type:"system",subtype:"task_started",task_id:"build"};
            yield {type:"system",subtype:"task_notification",task_id:"build",status:"failed",summary:"build failed"};
            yield {type:"result",structured_output:{status:"completed",summary:"unverified readiness",evidence:"fixture",retained_background:true}};
          }else{
            if(!message.message.content[0].text.includes("build failed"))throw Error("missing failure context");
            yield {type:"result",structured_output:{status:"completed",summary:"reconciled readiness",evidence:"fixture",retained_background:true}};
            yield {type:"system",subtype:"task_notification",task_id:"service",status:"completed"};
          }
        }
      })();
      run.close=()=>{};
      return run;
    }
  `;
  const loader=`import {registerHooks} from "node:module";registerHooks({resolve(specifier,context,next){if(specifier==="@anthropic-ai/claude-agent-sdk")return {url:"data:text/javascript,"+encodeURIComponent(${JSON.stringify(fixture)}),shortCircuit:true};return next(specifier,context);}});`;
  const bridge=fileURLToPath(new URL("./bridge.mjs",import.meta.url));
  const child=spawn(process.execPath,["--import","data:text/javascript,"+encodeURIComponent(loader),bridge,"run"]);
  let stdout="",stderr="";
  child.stdout.on("data",b=>stdout+=b);
  child.stderr.on("data",b=>stderr+=b);
  child.stdin.write(JSON.stringify({type:"start",cwd:process.cwd(),prompt:"fixture"})+"\n");
  const timer=setTimeout(()=>child.kill(),5000);
  try{
    const [code]=await once(child,"close");
    assert.equal(code,0,stderr+"\n"+stdout);
    const events=stdout.trim().split("\n").map(JSON.parse);
    const outcomes=events.filter(e=>e.kind==="thread.execution.completed");
    assert.equal(outcomes.length,1);
    assert.match(outcomes[0].data.result,/reconciled readiness/);
  }finally{clearTimeout(timer);child.kill();}
});
