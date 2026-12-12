#!/usr/bin/env python3
"""Measure chart inputs in three sequential, rotated rounds.

Uses bench/race/make_suite.py's unchanged V8 score.js and the existing
pluginbench/C hosts. Supply --bin (suite-default, suite-jit, suite-other,
plugin-default, plugin-jit), --suite, --scenarios, --qjs, --c-hosts, --out.
Run inside a memory-limited scope; builds belong on separate CPUs.
Every complete round holds --lock once. V8 uses --cpu/GOMAXPROCS=1;
plugins use CPUs 0-7/GOMAXPROCS=8. Checks use the build CPUs. Raw runs,
checksums, dates and exact commands are retained. Plugin measurements resume
from accepted rows if interrupted; use a fresh output directory for V8.
V8 selection is the whole run with the median total; plugin cells use
median throughput; memory is the peak of five snapshots in one run.
"""
import argparse, datetime, fcntl, hashlib, json, os, pathlib, subprocess, time, resource

p=argparse.ArgumentParser(description=__doc__)
for key in ('bin','suite','scenarios','qjs','c-hosts','out'):
    p.add_argument('--'+key,required=True,type=pathlib.Path)
p.add_argument('--lock',type=pathlib.Path,default=pathlib.Path.home()/'moejs-bench/lock')
p.add_argument('--cpu',type=int,default=10)
p.add_argument('--memory-canary',type=pathlib.Path,help='fixed reference plugin runner used to calibrate the memory canary')
p.add_argument('--phase',choices=('all','v8','plugin'),default='all')
a=p.parse_args(); a.out.mkdir(parents=True,exist_ok=True)
if a.phase in ('all','plugin') and a.memory_canary is None: p.error('--memory-canary is required for plugin measurements')
env={k:v for k,v in os.environ.items() if not k.startswith('MOEJS_JIT')}
env['GOMAXPROCS']='1'
def cpu_read():
    busy=steal=0
    for line in pathlib.Path('/proc/stat').read_text().splitlines():
        fields=line.split()
        if fields[0] in ['cpu'+str(i) for i in range(8)]:
            ns=list(map(int,fields[1:])); busy+=sum(ns[i] for i in (0,1,2,5,6)); steal+=ns[7]
    hz=os.sysconf('SC_CLK_TCK')
    return busy/hz,steal/hz

def run(cmd, extra=None, stem='run'):
    ee=dict(env); ee.update(extra or {})
    is_plugin=not stem.startswith('v8-')
    ee['GOMAXPROCS']='8' if is_plugin else '1'
    cmd=["taskset","-c", "0-9,11-19,24-47" if stem.startswith("check-") else "0-7" if is_plugin else str(a.cpu)]+[str(x) for x in cmd]
    started=datetime.datetime.now().astimezone().isoformat()
    before=cpu_read(); usage=resource.getrusage(resource.RUSAGE_CHILDREN); tick=time.monotonic()
    r=subprocess.run(cmd,env=ee,capture_output=True,text=True,timeout=600)
    wall=time.monotonic()-tick; after=cpu_read(); used=resource.getrusage(resource.RUSAGE_CHILDREN)
    own=used.ru_utime+used.ru_stime-usage.ru_utime-usage.ru_stime
    run.last_usage=dict(others=max(0,(after[0]-before[0]-own)/wall),steal=(after[1]-before[1])/wall)
    (a.out/(stem+'.stdout')).write_text(r.stdout)
    (a.out/(stem+'.stderr')).write_text(r.stderr)
    with (a.out/'commands.jsonl').open('a') as f:
        f.write(json.dumps(dict(started=started,command=cmd,env={**(extra or {}),'GOMAXPROCS':ee['GOMAXPROCS']},exit=r.returncode))+'\n')
    if r.returncode: raise RuntimeError(f'{stem}: exit {r.returncode}: {r.stderr[-2000:]}')
    return r.stdout

def parse(out):
    for line in reversed(out.splitlines()):
        if line.startswith('{'): return json.loads(line)
    raise ValueError('No JSON result')

v8=[('moejs','suite-default','moejs',{}),
    ('moejs + JIT (baseline)','suite-jit','moejs',{'MOEJS_JIT':'1','MOEJS_JIT_OPT':'0'}),
    ('moejs + JIT (tier D)','suite-jit','moejs',{'MOEJS_JIT':'1','MOEJS_JIT_OPT':'1'})]
v8 += [(label,'suite-other',key,{}) for label,key in [('go-quickjs','go-quickjs'),('modernc','modernc'),('goant','goant'),('goja','goja'),('Sobek','sobek')]]
v8 += [('QuickJS (C)',None,None,{})]
engines=['moejs-nocopy','moejs','moejs-jit-nocopy','moejs-jit','sobek','modernc','quickjs-go','quickjs-go-nocheck','c-bellard','c-ng-o3']
scenarios=['small','agent100k','big8m','multi8x1m']
def plugin(e,s,w=1,memory=False,check=None):
    extra={}
    if e.startswith('c-'):
        exe=('inuse-' if memory else 'host-')+('bellard' if e=='c-bellard' else 'ng-o3')
        cmd=[a.c_hosts/exe,'-engine',e,'-warm','2','-dur','3' if memory else '8' if s in scenarios[2:] else '6']
        if memory: cmd+=['-park','5']
    else:
        jit=e.startswith('moejs-jit')
        key=e.replace('moejs-jit','moejs')
        cmd=[a.bin/('plugin-jit' if jit else 'plugin-default'),'-engine',key,'-warm','2s','-dur','3s' if memory else '8s' if s in scenarios[2:] else '6s']
        if jit: extra={'MOEJS_JIT':'1','MOEJS_JIT_OPT':'1'}
        if memory: cmd+=['-inuse','5']
    cmd+=['-dir',a.scenarios,'-scenario',s,'-workers',str(w)]
    if check: cmd+=['-check',check]
    return cmd,extra

def plugin_measure(e,s,w,rep,memory=False,revision=0):
    for attempt in range(1,4):
        deadline=time.monotonic()+600
        while True:
            cr=parse(run([a.c_hosts/'host-bellard','-engine','canary','-dir',a.scenarios,'-scenario','small','-workers','8','-warm','0.5','-dur','1'],stem='canary-cpu'))['rps']
            cm=None
            if memory or s in scenarios[2:]:
                cm=parse(run([a.memory_canary,'-engine','moejs-nocopy','-dir',a.scenarios,'-scenario','big8m','-workers','8','-warm','1s','-dur','2s'],stem='canary-memory'))['rps']
            if cr>=211000 and (cm is None or cm>=440): break
            if time.monotonic()+30>=deadline: raise RuntimeError(f'canary did not recover in ten minutes: {cr}, {cm}')
            print('canary waiting',cr,cm,flush=True);time.sleep(30)
        cmd,ee=plugin(e,s,w,memory=memory)
        stem=f"{'memory' if memory else 'plugin'}-r{rep}-{e}-{s}-{w}-rev{revision}-try{attempt}"
        row=parse(run(cmd,ee,stem=stem))
        if row.get('failed') or (memory and row.get('samples')!=5): raise RuntimeError(row)
        row.update(engine=e,rep=rep,measured=datetime.date.today().isoformat(),canary=cr,canary_mem=cm,**run.last_usage)
        with (a.out/'plugin-attempts.jsonl').open('a') as f: f.write(json.dumps(row)+'\n')
        if row['others']<=0.25 and row['steal']<=0.25: return row
        if attempt==3: raise RuntimeError(f'CPU remained noisy: {row}')
        print('retry noisy cell',e,s,w,flush=True);time.sleep(20)

if a.phase in ('all','plugin'):
    # Check every request before timing, including both JIT input paths.
    for s in scenarios:
        hashes={}
        for e in engines:
            dst=a.out/f'check-{e}-{s}.txt'
            cmd,ee=plugin(e,s,check=dst)
            run(cmd,ee,stem=f'check-{e}-{s}')
            hashes[e]=hashlib.sha256(dst.read_bytes()).hexdigest()
        if hashes['moejs'] != hashes['moejs-jit'] or hashes['moejs-nocopy'] != hashes['moejs-jit-nocopy']:
            raise RuntimeError(f'JIT changed results for {s}: {hashes}')
        with (a.out/'checks.jsonl').open('a') as f: f.write(json.dumps(dict(scenario=s,sha256=hashes))+'\n')
        print('checked',s,flush=True)

accepted = set()
if a.phase in ('all','plugin') and (a.out/'plugin.jsonl').exists():
    for line in (a.out/'plugin.jsonl').read_text().splitlines():
        r=json.loads(line)
        key=(r['engine'],r['scenario'],r['workers'],r['rep'],'peak_mib' in r)
        if key in accepted: raise RuntimeError(f'duplicate accepted measurement: {key}')
        accepted.add(key)

for rep in range(1,4):
    print('waiting for round lock',rep,flush=True)
    with a.lock.open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX)
        print('round',rep,'started',datetime.datetime.now().astimezone().isoformat(),flush=True)
        if a.phase in ('all','v8'):
            for i in range(len(v8)):
                name,b,key,ee=v8[(i+(rep-1)*3)%len(v8)]
                stem=f'v8-r{rep}-{i}'
                cmd=[a.bin/b,'-engine',key,a.suite/'score.js'] if b else [a.qjs,a.suite/'score-cli.js']
                row=parse(run(cmd,ee,stem=stem))
                if row.get('errors') or len(row['scores'])!=9: raise RuntimeError(row)
                row.update(engine=name,rep=rep,measured=datetime.date.today().isoformat())
                with (a.out/'v8.jsonl').open('a') as f: f.write(json.dumps(row)+'\n')
                print('v8',rep,name,row['scores']['Score'],flush=True)
        if a.phase in ('all','plugin'):
            cell=0
            for s in scenarios:
                for w in (1,8,32):
                    for i in range(len(engines)):
                        e=engines[(i+rep-1+cell)%len(engines)]
                        if (e,s,w,rep,False) in accepted: continue
                        row=plugin_measure(e,s,w,rep)
                        with (a.out/'plugin.jsonl').open('a') as f: f.write(json.dumps(row)+'\n')
                    print('plugin',rep,s,w,'done',flush=True);cell+=1
            for s in (scenarios[2:] if rep == 3 else []):
                for e in engines:
                    if e=='modernc': continue # no reliable live-byte allocator count
                    if (e,s,32,rep,True) in accepted: continue
                    row=plugin_measure(e,s,32,rep,memory=True)
                    with (a.out/'plugin.jsonl').open('a') as f: f.write(json.dumps(row)+'\n')
                print('memory',rep,s,'done',flush=True)
    print('round',rep,'finished',flush=True)

if a.phase in ('all','plugin'):
    for revision in range(1,7):
        rows=[json.loads(line) for line in (a.out/'plugin.jsonl').read_text().splitlines()]
        flagged=[]
        for i,row in enumerate(rows):
            if 'rps' not in row: continue
            peers=[x['rps'] for x in rows if 'rps' in x and (x['engine'],x['scenario'],x['workers'])==(row['engine'],row['scenario'],row['workers']) and x['rep']!=row['rep']]
            if len(peers)==2 and row['rps']<0.95*min(peers): flagged.append(i)
        if not flagged: break
        if revision == 6: raise RuntimeError('outliers remain after five retry passes')
        print('outlier pass',revision,'cells',len(flagged),flush=True)
        with a.lock.open('a') as lock:
            fcntl.flock(lock,fcntl.LOCK_EX)
            for i in flagged:
                row=rows[i];rows[i]=plugin_measure(row['engine'],row['scenario'],row['workers'],row['rep'],revision=revision)
        (a.out/'plugin.jsonl').write_text(''.join(json.dumps(x)+'\n' for x in rows))
