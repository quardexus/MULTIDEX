import { createRequestID } from '../api.js';

// Keep unfinished answers while navigating this window. Secret inputs stay in
// volatile memory; they are never written to browser storage.
const conversationQuestionDrafts=new Map();

// Answers belong to one saved question. The server resumes a stopped dialog
// only after an explicit answer and deduplicates retries of that exact receipt.
export function createConversationQuestions({container,api,t,place,current=()=>true,refresh=async()=>{},preserveLayout=()=>()=>{}}) {
  const rows=new Map();
  let session='',turnID='',ordered=[],disposed=false,readonly=false,superseded=false;
  const node=(tag,cls,parent)=>{const el=document.createElement(tag);el.className=cls;parent?.appendChild(el);return el;};
  const put=(el,value)=>{if(el.textContent!==value)el.textContent=value;};
  const path=(owner,id)=>'/api/v1/agent/sessions/'+encodeURIComponent(owner)+'/questions/'+encodeURIComponent(id);
  const owned=row=>!disposed&&rows.get(row.id)===row&&current({session:row.session,turn:row.turn});
  const final=record=>record.state!=='waiting'&&!(record.state==='interrupted'&&record.answerable===true&&!superseded);
  const draftKey=row=>row.session+'/'+row.turn+'/'+row.id;
  function remember(row) {
    if(final(row.record)&&row.record.durable===true){conversationQuestionDrafts.delete(draftKey(row));return;}
    const value={prompts:JSON.stringify(row.record.questions),pending:row.pending,items:row.items.map(item=>({id:item.spec.id,selected:item.options.filter(option=>option.input.checked).map(option=>option.value),other:item.other?.value||''}))};
    conversationQuestionDrafts.delete(draftKey(row));conversationQuestionDrafts.set(draftKey(row),value);
    while(conversationQuestionDrafts.size>64)conversationQuestionDrafts.delete(conversationQuestionDrafts.keys().next().value);
  }
  const bytes=value=>new TextEncoder().encode(value).length;
  const answerJSON=value=>JSON.stringify(value).replace(/[<>&\u2028\u2029]/g,char=>'\\u'+char.charCodeAt(0).toString(16).padStart(4,'0'));
  const sameAnswers=(a,b)=>JSON.stringify(Object.keys(a||{}).sort().map(key=>[key,a[key]?.answers]))===JSON.stringify(Object.keys(b||{}).sort().map(key=>[key,b[key]?.answers]));
  function answerLimit(answers) {
    return Object.values(answers).some(value=>value.answers.length>8||value.answers.some(text=>bytes(text)>4096))||
      bytes(answerJSON({request_id:'x'.repeat(128),answers}))>16384?t('agent.question_limit'):'';
  }
  function values(row) {
    const answers={};
    for(const item of row.items) {
      const selected=item.options.filter(option=>option.input.checked).map(option=>option.value);
      const extra=item.other?.value.trim()||'';
      if(extra){if(!item.spec.multiple)selected.length=0;selected.push(extra);}
      answers[item.spec.id]={answers:[...new Set(selected)]};
    }
    return answers;
  }
  const missingAnswers=(row,answers=values(row))=>row.items.filter(item=>!answers[item.spec.id]?.answers.length);
  function focusMissing(row) {
    const item=missingAnswers(row)[0],input=item?.options[0]?.input||item?.other;
    if(!input||input.disabled)return;
    item.fieldset.scrollIntoView?.({block:'nearest'});input.focus({preventScroll:true});
  }
  function paint(row) {
    const record=row.record,done=final(record)&&record.durable===true,blocked=readonly||row.busy||done||record.durable!==true;
    const hasAnswer=record.state==='answered'&&record.durable===true;
    put(row.heading,t(hasAnswer?'agent.question_answered':done?'agent.question_interrupted':'agent.question_title'));
    put(row.status,t(row.busy?'agent.question_saving':record.durable!==true?'agent.question_unsaved':row.answeredElsewhere?'agent.question_answered_elsewhere':hasAnswer?'agent.question_sent':done?'agent.question_stopped':'agent.question_waiting'));
    row.root.dataset.state=record.state;
    row.root.classList.toggle('is-disabled',blocked);
    if(done&&!row.finalized){
      if(row.root.contains(document.activeElement)||row.restoreFocus&&document.activeElement===document.body)row.summary.focus({preventScroll:true});
      row.restoreFocus=false;row.finalized=true;row.root.open=false;conversationQuestionDrafts.delete(draftKey(row));
    }
    for(const item of row.items) {
      put(item.legend,item.spec.header||t('agent.question_title'));
      put(item.prompt,item.spec.question||'');
      for(const option of item.options){option.input.disabled=blocked;put(option.label,option.value);put(option.description,option.detail);}
      if(item.other){item.other.disabled=blocked;put(item.otherLabel,t(item.options.length?'agent.question_other':'agent.question_answer'));item.other.placeholder=t('agent.question_placeholder');}
      if(hasAnswer) {
        const answered=record.answers?.[item.spec.id]?.answers||[];
        for(const option of item.options)option.input.checked=answered.includes(option.value);
        if(item.other){const value=answered.filter(value=>!item.options.some(option=>option.value===value)).join('\n');if(item.other.value!==value)item.other.value=value;}
      }
    }
    put(row.submit,t(row.busy?'agent.question_saving':'agent.question_submit'));
    row.submit.classList.toggle('hidden',done);
    const answers=values(row),limit=answerLimit(answers),missing=missingAnswers(row,answers);
    row.submit.disabled=blocked||!!limit||missing.length>0;
    const needsAnswer=!blocked&&missing.length>0;
    put(row.missing,needsAnswer?t('agent.question_waiting')+': '+missing.map(item=>`${row.items.indexOf(item)+1}. ${item.spec.header||t('agent.question_title')}`).join('; '):'');
    row.missing.classList.toggle('hidden',!needsAnswer);
    row.submit.setAttribute('aria-describedby',needsAnswer?row.missing.id:'');
    const error=row.errorText||limit;put(row.error,error);row.error.classList.toggle('hidden',!error);
  }
  function accept(row,record) {
    if(!record||record.question_id!==row.id||record.session_id!==row.session||record.turn_id!==row.turn||record.durable!==true||record.state!=='answered')return false;
    row.record=record;row.errorText='';return true;
  }
  async function submit(row) {
    if(!owned(row)||row.busy||readonly||final(row.record)||row.record.durable!==true)return;
    const answers=values(row);
    if(missingAnswers(row,answers).length){paint(row);focusMissing(row);return;}
    if(answerLimit(answers))return;
    const signature=JSON.stringify(answers);
    try {if(row.pending?.signature!==signature)row.pending={signature,body:{request_id:createRequestID(),answers}};}
    catch(error){row.errorText=error.message||String(error);paint(row);return;}
    remember(row);
    const body=row.pending.body;
    row.restoreFocus=row.root.contains(document.activeElement);row.busy=true;row.errorText='';paint(row);
    try {
      let receipt;
      try {receipt=await api('POST',path(row.session,row.id)+'/answer',body);}
      catch(error) {
        // The question can be answered at most once. Reconcile the saved state
        // without repeating a tool call or guessing that a timeout meant failure.
        try {receipt=await api('GET',path(row.session,row.id));}catch(_){}
        if(!receipt||receipt.state!=='answered')throw error;
      }
      if(!owned(row))return;
      const restore=preserveLayout(row.summary,true);
      if(!accept(row,receipt))throw new Error(t('chat.result_changed'));
      row.answeredElsewhere=receipt.request_id!==body.request_id||!sameAnswers(receipt.answers,body.answers);
      if(row.answeredElsewhere)row.errorText=t('agent.question_answered_elsewhere');
      paint(row);restore();
      row.pending=null;
      // A refresh failure must not erase an already confirmed answer.
      try {await refresh();}catch(_){}
    }catch(error){if(owned(row)){row.errorText=error.message||String(error);paint(row);}}
    finally{if(owned(row)){row.busy=false;paint(row);}}
  }
  function create(record) {
    const root=node('details','agent-question-card'),summary=node('summary','agent-question-summary',root);
    const heading=node('span','agent-question-heading',summary),status=node('span','agent-question-status',summary);
    status.setAttribute('role','status');status.setAttribute('aria-live','polite');
    const form=node('form','agent-question-form',root);
    const row={root,summary,heading,status,form,items:[],id:record.question_id,session,turn:turnID,record,busy:false,errorText:'',finalized:false};
    root.open=!final(record)||record.durable!==true;
    let restore;
    summary.addEventListener('click',()=>{restore=preserveLayout(summary);queueMicrotask(()=>{restore?.();restore=null;});});
    root.addEventListener('toggle',()=>{restore?.();restore=null;});
    for(const spec of record.questions||[]) {
      const fieldset=node('fieldset','agent-question',form),legend=node('legend','',fieldset),prompt=node('p','agent-question-prompt',fieldset);
      const item={fieldset,legend,prompt,spec,options:[]};
      for(const option of spec.options||[]) {
        const optionRoot=node('label','agent-question-option',fieldset),input=node('input','',optionRoot);
        input.type=spec.multiple?'checkbox':'radio';input.name=record.question_id+':'+spec.id;input.value=option.label;
        const content=node('span','agent-question-option-copy',optionRoot),label=node('span','agent-question-option-label',content),description=node('span','agent-question-option-description',content);
        item.options.push({input,label,description,value:option.label,detail:option.description||''});
        input.addEventListener('change',()=>{
          if(!spec.multiple&&input.checked){for(const other of item.options)if(other.input!==input)other.input.checked=false;if(item.other)item.other.value='';}
          row.errorText='';remember(row);paint(row);
        });
      }
      if(!item.options.length||spec.allow_other!==false) {
        const label=node('label','agent-question-free',fieldset);
        item.otherLabel=node('span','',label);item.other=node(spec.secret?'input':'textarea','agent-question-input',label);
        if(spec.secret)item.other.type='password';else item.other.rows=2;
        item.other.maxLength=4096;item.other.autocomplete='off';
        item.other.addEventListener('input',()=>{if(!spec.multiple&&item.other.value.trim())for(const option of item.options)option.input.checked=false;row.errorText='';remember(row);paint(row);});
        item.other.addEventListener('keydown',event=>{if(event.key==='Enter'&&(event.ctrlKey||event.metaKey)){event.preventDefault();void submit(row);}});
      }
      row.items.push(item);
    }
    const draft=conversationQuestionDrafts.get(draftKey(row));
    if(draft&&draft.prompts===JSON.stringify(record.questions)&&!final(record)) {
      row.pending=draft.pending;
      for(const item of row.items) {
        const value=draft.items.find(saved=>saved.id===item.spec.id);if(!value)continue;
        for(const option of item.options)option.input.checked=value.selected.includes(option.value);
        if(item.other)item.other.value=value.other;
      }
    }
    row.error=node('div','agent-question-error hidden',form);row.error.setAttribute('role','alert');
    row.missing=node('a','agent-question-missing hidden',form);row.missing.id='agent-question-missing-'+record.question_id;row.missing.href='#'+row.missing.id;row.missing.setAttribute('aria-live','polite');
    row.missing.addEventListener('click',event=>{event.preventDefault();focusMissing(row);});
    row.submit=node('button','btn btn--sm agent-question-submit',form);row.submit.type='submit';
    form.addEventListener('submit',event=>{event.preventDefault();void submit(row);});
    return row;
  }
  return {
    update(owner,turn,{disabled=false,superseded:isSuperseded=false}={}) {
      if(disposed)return;
      session=owner;turnID=turn.id;readonly=disabled;superseded=!!isSuperseded;
      const records=turn.questions||[],keep=new Set(records.map(record=>record.question_id));
      for(const [id,row] of rows)if(!keep.has(id)){row.root.remove();rows.delete(id);}
      ordered=records.map(record=>{
        let row=rows.get(record.question_id);
        if(!row){row=create(record);rows.set(row.id,row);}
        // A stale poll must not reopen a question with an acknowledged answer.
        if(row.record.state!=='answered'||row.record.durable!==true||record.state==='answered'&&record.durable===true)row.record=record;
        const step=(turn.steps||[]).findIndex(value=>value.id===record.step_id);
        row.after=step>=0?step+1:Math.min((turn.steps||[]).length,Math.max(0,record.after_step??(turn.steps||[]).length));
        paint(row);return row;
      });
    },
    itemsAfter(index){return ordered.filter(row=>row.after===index).map(row=>({node:row.root,at:row.record.created_at,key:'question:'+row.id}));},
    placeAfter(index,previous) {for(const row of ordered)if(row.after===index)previous=place(container,row.root,previous);return previous;},
    dispose(){disposed=true;for(const row of rows.values())row.root.remove();rows.clear();ordered=[];},
  };
}
