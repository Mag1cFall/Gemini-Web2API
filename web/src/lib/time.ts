import { useEffect, useState } from 'react'

// useNow 返回按 interval 毫秒刷新的当前时间，用于相对时间与倒计时
export function useNow(interval: number) {
  const [now, setNow] = useState(() => new Date())
  useEffect(() => {
    const timer = setInterval(() => {
      setNow(new Date())
    }, interval)
    return () => {
      clearInterval(timer)
    }
  }, [interval])
  return now
}

// useElapsed 在操作持续超过 1 秒后每秒返回已用秒数，未进行时返回 0
export function useElapsed(active: boolean) {
  const [seconds, setSeconds] = useState(0)
  useEffect(() => {
    if (!active) return
    const started = Date.now()
    const timer = setInterval(() => {
      setSeconds(Math.floor((Date.now() - started) / 1000))
    }, 1000)
    return () => {
      clearInterval(timer)
      setSeconds(0)
    }
  }, [active])
  return active ? seconds : 0
}
