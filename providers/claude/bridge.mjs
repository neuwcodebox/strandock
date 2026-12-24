// Thin local adapter for the official Agent SDK; stdout is Strandock JSONL only.
import { query } from "@anthropic-ai/claude-agent-sdk";
import { createInterface } from "node:readline";
import { randomUUID } from "node:crypto";

const send = (type, payload) => process.stdout.write(JSON.stringify({type,...payload})+"\n");
const mode = process.argv[2];
const outcomeSchema = {
  type: "object", additionalProperties: false,
  required: ["status", "summary", "evidence", "retained_background"],
  properties: {
    status: {type: "string", enum: ["completed", "blocked", "incomplete"]},
    summary: {type: "string"}, evidence: {type: "string"}, retained_background: {type: "boolean"}
  }
};
const bound = (text) => String(text ?? "").slice(0, 128 * 1024);
// A Thread workspace, including attached files and cloned repositories, is
// untrusted configuration. SDK isolation disables implicit hooks/settings and
// strict MCP prevents workspace-defined executable servers from autostarting.
const isolatedOptions = cwd => ({cwd, settingSources:[], strictMcpConfig:true, skills:[]});
if (mode === "probe") {
  // Do not use a paid model request for discovery. Initialization is empty.
  const empty = async function*(){};
  const session = query({prompt:empty(), options:isolatedOptions(process.cwd())});
  try {
    const models = await session.supportedModels();
    const account = await session.accountInfo();
    const ready = Boolean(account.tokenSource || account.apiKeySource || (account.apiProvider && account.apiProvider !== "firstParty"));
    send("probe",{models,ready:ready && models.length>0});
  } finally {session.close();}
} else if (mode === "run") {
  const lines=createInterface({input:process.stdin, crlfDelay:Infinity});
  let q, initial, terminal, interrupted=false, executionStopped=false, inFlight=false, open=true, lastIncomplete="", resultReported=false;
  const pending=new Map(), tasks=new Map(), messages=[], failures=[];
  let backgroundActive=false, reconciledFailure=false;
  const syncBackground=()=>{
    const active=tasks.size>0;
    if(active!==backgroundActive){
      backgroundActive=active;
      send("event",{kind:active?"thread.background_active":"thread.background_finished",data:{background_active:active}});
    }
  };
  const recordFailure=(event,status)=>{
    if(interrupted)return;
    const reason=String(event.summary??event.reason??status).slice(0,2048);
    const detail=`Background task ${event.task_id}: ${status}: ${reason}`;
    if(resultReported)send("event",{kind:"thread.background_failed",data:{reason:detail}});
    else if(failures.length<16)failures.push(detail);
  };
  let wake;
  async function* input(){
    while(open&&!executionStopped){
      if(inFlight||!messages.length){await new Promise(resolve=>wake=resolve);continue;}
      const {text,continuation}=messages.shift();
      inFlight=true;
      if(continuation) send("event",{kind:"turn.started",turn_id:randomUUID(),data:{}});
      yield {type:"user",uuid:randomUUID(),message:{role:"user",content:[{type:"text",text}]},parent_tool_use_id:null,session_id:""};
    }
  }
  const signalInput=()=>{wake?.();wake=null;};
  const enqueue=(text,continuation=false)=>{if(!open||executionStopped||resultReported)return false;messages.push({text,continuation});signalInput();return true;};
  const stopInput=()=>{open=false;messages.length=0;signalInput();};
  const maybeFinish=()=>{
    if(!terminal || pending.size || (!executionStopped&&(terminal.queued_turn_count ?? 0)>0)) return;
    const report = terminal.structured_output;
    const running = tasks.size>0;
    // A turn can yield a result while a retained service remains alive. Deliver
    // already accepted steering before freezing the execution's final report.
    if (!executionStopped && !resultReported && messages.length && !failures.length) {
      terminal=null;interrupted=false;inFlight=false;signalInput();return;
    }
    if (resultReported) {
      if (!running) { stopInput(); terminal=null; }
      return;
    }
    const reportTerminal=(kind,data)=>{
      send("event",{kind,data});
      if(running){
        resultReported=true;
        executionStopped=true;
        messages.length=0;
      } else {
        terminal=null;
        stopInput();
      }
    };
    if (!interrupted && failures.length && (!running || report?.retained_background)) {
      const details=failures.join("\n");
      if(!executionStopped&&!terminal.is_error&&!reconciledFailure&&report?.status!=="blocked"){
        reconciledFailure=true;
        failures.length=0;
        terminal=null;
        inFlight=false;
        messages.unshift({text:"A background task did not finish successfully. Inspect its actual outcome and reconcile the original request before claiming completion. Recover safe remaining work without duplicating side effects, or report the blocker.\n"+details,continuation:true});
        signalInput();
        return;
      }
      reportTerminal(report?.status==="blocked"?"thread.execution.blocked":"thread.execution.failed",{reason:details,result:bound(report?.summary??terminal.result)});
      return;
    }
    if (running) {
      if(!interrupted&&(terminal.is_error||report?.status==="blocked")){
        reportTerminal(terminal.is_error?"thread.execution.failed":"thread.execution.blocked",{reason:bound(terminal.stop_reason??"Provider reported a blocker"),result:bound(report?.summary??terminal.result)});
      }else if (!interrupted && report?.status==="completed" && report.retained_background && report.evidence && !failures.length) {
        reportTerminal("thread.execution.completed",{result:bound(report.summary+"\nVerification: "+report.evidence)});
      }
      return;
    }
    if (!interrupted && !terminal.is_error && report?.status==="incomplete" && report.summary!==lastIncomplete) {
      lastIncomplete=report.summary;
      terminal=null;
      inFlight=false;
      enqueue("Continue the original task using existing work. Avoid duplicate side effects. Finish and verify the result or report a real blocker.",true);
      return;
    }
    const kind=interrupted?"thread.execution.interrupted":terminal.is_error?"thread.execution.failed":
      report?.status==="completed" && report.evidence?"thread.execution.completed":"thread.execution.blocked";
    send("event",{kind,data:{result:bound(report?.summary ?? terminal.result),reason:kind==="thread.execution.blocked"?"Provider reported incomplete or unverified outcome":terminal.stop_reason??"",...(report?.evidence ? {result:bound(report.summary+"\nVerification: "+report.evidence)}:{})}});
    terminal=null;
    stopInput();
  };
  lines.on("line",async line=>{
    let x;
    try{x=JSON.parse(line);}catch{return;}
    if(!initial){
      if(x.type!=="start")return;
      initial=x;
      enqueue(x.prompt+"\nComplete the requested task, resolve routine decisions within scope, verify and report the actual result as structured status, summary, evidence and retained_background.");
      const options={...isolatedOptions(x.cwd),permissionMode:"default",outputFormat:{type:"json_schema",schema:outcomeSchema},
        canUseTool:async(name,toolInput,context)=>{
          if(executionStopped)return {behavior:"deny",message:"Execution interrupted"};
          const id=randomUUID(),kind="approval";
          send("event",{kind:"thread.approval_required",data:{question:{id,kind,method:name,params:toolInput}}});
          const a=await new Promise(resolve=>{
            pending.set(id,resolve);
            context.signal?.addEventListener("abort",()=>{pending.delete(id);resolve(null);send("event",{kind:"thread.request_resolved",data:{question_id:id}});},{once:true});
          });
          if(!a)return {behavior:"deny",message:"Request cancelled"};
          if(name==="AskUserQuestion"){
            if(!a.answers||typeof a.answers!=="object")return {behavior:"deny",message:"No valid answers"};
            return {behavior:"allow",updatedInput:{...toolInput,answers:a.answers}};
          }
          return a.decision==="accept"?{behavior:"allow",updatedInput:toolInput}:{behavior:"deny",message:"Operator declined"};
        }};
      if(x.native_id)options.resume=x.native_id;
      if(x.model)options.model=x.model;
      if(x.effort)options.effort=x.effort;
      try{
        q=query({prompt:input(),options});
        for await (const event of q){
          if(event.type==="system"&&event.subtype==="init")send("event",{kind:"thread.execution.started",data:{native_id:event.session_id,model:event.model,effort:x.effort??""}});
          if(event.type==="assistant"){
            const text=event.message.content.filter(x=>x.type==="text").map(x=>x.text).join("\n");
            if(text)send("event",{kind:"message.completed",data:{text:bound(text)}});
          }
          if(event.type==="system"&&event.subtype==="task_started"){
            tasks.set(event.task_id,event.run_id??"");
            syncBackground();
          }
          if(event.type==="system"&&event.subtype==="task_notification"){
            const current=tasks.get(event.task_id);
            // A delayed notification from an earlier run must not remove a
            // newer run with the same task ID.
            if(current&&event.run_id&&event.run_id<current)continue;
            tasks.delete(event.task_id);
            if(event.status!=="completed")recordFailure(event,event.status??"unverified");
            syncBackground();
            maybeFinish();
          }
          if(event.type==="system"&&event.subtype==="background_tasks_changed"){
            const live=new Map(event.tasks.map(task=>[task.task_id,task.run_id??""]));
            for(const [id,run] of tasks){
              if(!live.has(id)&&!interrupted){
                recordFailure({task_id:id,run_id:run},"ended without a terminal result");
              }
            }
            tasks.clear();
            for(const [id,run] of live)tasks.set(id,run);
            syncBackground();
            maybeFinish();
          }
          if(event.type==="result"){
            terminal=event;
            if(event.stop_reason==="tool_deferred"){
              if(!resultReported) send("event",{kind:"thread.execution.blocked",data:{reason:"Claude deferred tool requires provider-specific resume"}});
              resultReported=true;
              executionStopped=true;
              messages.length=0;
              // A deferred tool ends the execution, not the lifetime of tasks
              // the SDK has already started. Keep reading task notifications.
            }
            maybeFinish();
          }
        }
      }catch(err){send("event",{kind:"thread.execution.blocked",data:{reason:"Claude SDK: "+String(err.message??err)}});}
      finally{stopInput();q?.close();lines.close();}
    } else if(x.type==="answer"){
      const resolve=pending.get(x.id);if(resolve){pending.delete(x.id);resolve(x.answer);send("event",{kind:"thread.request_resolved",data:{question_id:x.id}});}
    } else if(x.type==="steer"){
      if(!enqueue(x.prompt,true))send("event",{kind:"thread.control_failed",data:{reason:"Execution is no longer accepting input"}});
      else maybeFinish();
    }
    else if(x.type==="interrupt"){
      interrupted=true;
      if(x.scope==="execution"){
        executionStopped=true;
        stopInput();
        for(const [id,resolve] of pending){pending.delete(id);resolve(null);send("event",{kind:"thread.request_resolved",data:{question_id:id}});}
      }
      try{
        await q?.interrupt();
        if(x.scope==="execution")for(const id of tasks.keys())await q?.stopTask(id);
      }catch(err){send("event",{kind:"thread.control_failed",data:{reason:String(err.message??err)}});}
    }
  });
}
