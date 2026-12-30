(a => {
  if (location.origin !== a.origin) return {error:'unexpected origin'}
  const visible = e => e.checkVisibility({visibilityProperty:true, opacityProperty:true}) && e.getClientRects().length
  const all = (sel, root=document) => [...root.querySelectorAll(sel)].filter(visible)
  const enabled = e => e && !e.disabled && e.getAttribute('aria-disabled') !== 'true'
  const label = e => (e?.getAttribute('aria-label') || e?.innerText || '').trim()
  const wait = {wait:true,reason:'Gemini composer not ready'}
  const pending = reason => ({wait:true,reason})
  if (all('input[type=password],iframe[src*="recaptcha"]').length) return {error:'interactive verification required'}
  const mail = /[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/ig
  const accounts = all('a[href^="https://accounts.google.com/SignOutOptions"], [aria-label*="google account" i], [aria-label*="Google 帐号"], [aria-label*="Google 账号"]')
  const emails = new Set(accounts.flatMap(e => label(e).match(mail) || []).map(s => s.toLowerCase()))
  const field = window.WIZ_global_data?.oPEP7c
  if (typeof field === 'string' && field.match(mail)?.[0] === field) emails.add(field.toLowerCase())
  if (emails.size > 1) return {error:'ambiguous Gemini account'}
  const [email] = emails
  if (!email) return all('a[href^="https://accounts.google.com/"]').some(e => /^(sign in|登录|登入)$/i.test(label(e))) ? {login:true} : pending('Gemini account not visible')
  if (a.email && email !== a.email) return {error:'Gemini account mismatch'}
  const buttons = all('button')
  const turns = () => [...document.querySelectorAll(a.enterprise ? 'app-chat-turns-agent' : 'model-response')]
  const busy = buttons.some(e => /^(stop( generating( response)?| generation| response)?|停止(生成(回答|回复|回覆)?|回答|回复|回覆)?)$/i.test(label(e)) || e.matches('.stop-button, .stop-icon'))
  if (a.op === 'answer') {
    const nodes = turns(), last = nodes.at(-1)
    if (nodes.length <= a.before || !visible(last)) return pending('Gemini answer not ready')
    const parts = all(a.enterprise ? '.agent-response .msg-text' : 'message-content .markdown',last)
    if (!parts.length && !a.enterprise) parts.push(...all('message-content',last))
    const text = parts.map(e => e.innerText).join('\n').trim()
    return {text,busy:busy || last.matches('[aria-busy=true],.loading') || !!last.querySelector('[aria-busy=true],.result-streaming,.loading-indicator')}
  }
  const inputs = all('textarea,[contenteditable=true],[role=textbox][contenteditable]').filter(e => enabled(e) && !e.readOnly && !e.closest('form[action*="accounts.google.com"], [role=dialog], model-response, app-chat-turns-agent'))
  if (busy) return pending('Gemini page busy')
  if (inputs.length !== 1) return wait
  const box = inputs[0]
  const picker = buttons.find(e => e.matches('.composer-model-btn'))
  // A preloaded document is usable only until its first conversation or draft.
  if (a.prepared && (turns().length || (a.op !== 'send' && (box.value ?? box.innerText ?? '').trim()))) return {error:'Gemini prepared page is not empty'}
  if (a.op === 'open') {
    if (!a.enterprise) return {email,models:[{id:'gemini-auto',name:'Auto'}]}
    if (!enabled(picker)) return pending('Gemini model picker not ready')
    if (!all('button[role=menuitemradio] .composer-model-row__label').length) picker.click()
    return {email}
  }
  if (a.op === 'list' || a.op === 'choose') {
    const rows = all('button[role=menuitemradio]').filter(e => e.querySelector('.composer-model-row__label'))
    if (!rows.length) return pending('Gemini model menu not ready')
    const options = []
    for (const row of rows.filter(enabled)) {
      const name = row.querySelector('.composer-model-row__label').innerText.trim()
      let id = row.dataset.modelId
      try {
        const encoded = row.getAttribute('jslog')?.match(/xFZKLc:([\w+/=]+)/)?.[1]
        if (!id && encoded) id = JSON.parse(atob(encoded))[1]
      } catch {}
      if (!id && /^(Auto|自动|自動)$/i.test(name)) id='auto'
      if (!id && /^[a-z0-9 ._-]+$/i.test(name)) id=name.replace(/\s+/g,'-')
      if (!name || typeof id !== 'string' || !/^[a-z0-9._-]+$/i.test(id)) continue
      id = 'gemini-' + id.toLowerCase().replace(/^gemini-/,'')
      options.push({id,name,row})
    }
    const unique = options.filter(o => options.filter(x => x.id===o.id || x.name===o.name).length===1)
    if (a.op==='list') return {models:unique.map(({id,name}) => ({id,name}))}
    const chosen = unique.find(x => x.id===a.model)
    if (!chosen) return {error:'requested Gemini model unavailable'}
    chosen.row.click()
    return {name:chosen.name}
  }
  // A stale button caption must not override a conflicting accessible label.
  if (a.enterprise && (!enabled(picker) || label(picker).split(/[:：]/).at(-1).trim() !== a.name)) return pending('Gemini model selection not confirmed')
  // Chromium represents an empty row as <div><br></div>. innerText counts
  // both the block boundary and its placeholder, adding a spurious newline.
  const editorText = root => {
    if (root.childNodes.length === 1 && root.firstChild.nodeName === 'BR') return ''
    let text = '', previousBlock = false
    for (const child of root.childNodes) {
      const block = child.nodeName === 'DIV' || child.nodeName === 'P'
      if (child.previousSibling && (block || previousBlock)) text += '\n'
      if (child.nodeType === Node.TEXT_NODE) text += child.data
      else if (child.nodeName === 'BR') text += '\n'
      else if (child.nodeType === Node.ELEMENT_NODE) text += editorText(child)
      previousBlock = block
    }
    return text
  }
  const clean = text => text.replace(/\r\n?/g,'\n').replace(/^[\u200b\ufeff]+|[\u200b\ufeff]+$/g,'').trim()
  const value = () => clean(box.value ?? editorText(box))
  const matchesPrompt = () => {
    const actual = value(), expected = a.prompt.trim()
    if (actual === expected) return true
    // Rich text insertion may use NBSP to display consecutive spaces. Keep
    // every indentation column, tab and line break in the comparison.
    return box.isContentEditable && actual.length === expected.length &&
      actual.replace(/\u00a0/g, (ch, i) => expected[i] === ' ' ? ' ' : ch) === expected
  }
  if (a.op==='fill') {
    if (value()) return {error:'Gemini composer already contains a draft'}
    box.focus({preventScroll:true})
    if (document.activeElement!==box) return wait
    // Chromium's insertText runs a separate edit (including the page's input
    // handlers) for each line. Large agent prompts can exhaust the renderer.
    if (a.prompt.length >= 8192 || a.prompt.split('\n', 65).length > 64) {
      const event = {bubbles:true, inputType:'insertText', data:a.prompt}
      if (box.dispatchEvent(new InputEvent('beforeinput',{...event,cancelable:true}))) {
        if (box instanceof HTMLTextAreaElement) {
          Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype,'value').set.call(box,a.prompt)
        } else {
          // Keep the editor's empty paragraph, if any. A single plain text
          // node preserves source code literally, including HTML and tabs.
          const root = box.childNodes.length === 1 && box.firstChild.nodeName === 'P' ? box.firstChild : box
          const text = document.createTextNode(a.prompt)
          root.style.whiteSpace = 'pre-wrap'
          root.replaceChildren(text)
          document.getSelection()?.collapse(text,text.length)
        }
        box.dispatchEvent(new InputEvent('input',event))
      }
      // A controlled input may handle beforeinput itself. The send action
      // rechecks the final value in either case. Never insert a second copy.
      return {}
    }
    // A managed textarea may cancel execCommand. Never insert a second copy.
    // 普通折叠空白的编辑器会把 Tab 写成空格。只在插入时保留原始空白。
    const preserve = box.isContentEditable && /[\t]| {2}/.test(a.prompt)
    const previous = box.style.whiteSpace
    let inserted
    try {
      if (preserve) box.style.whiteSpace = 'pre-wrap'
      inserted = document.execCommand('insertText',false,a.prompt)
    } finally {
      if (preserve) box.style.whiteSpace = previous
    }
    if (!inserted && !value() && box instanceof HTMLTextAreaElement) {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype,'value').set.call(box,a.prompt)
      box.dispatchEvent(new InputEvent('input',{bubbles:true,inputType:'insertText',data:a.prompt}))
    } else if (!inserted && !value()) return {error:'cannot fill Gemini composer'}
    return {}
  }
  if (a.op==='send') {
    if (!matchesPrompt()) return {error:'Gemini composer text mismatch'}
    const send = buttons.filter(e => enabled(e) && !e.closest('[role=dialog], model-response, app-chat-turns-agent') && /^(submit( prompt| message| question)?|send( message| prompt| query)?|发送(消息|提示|提示词)?|提交(提示|问题)?|傳送(訊息)?)$/i.test(label(e)))
    if (send.length!==1) return pending('Gemini send button not ready')
    const before = turns().length
    send[0].click()
    return {before}
  }
  return {error:'unknown Gemini action'}
})