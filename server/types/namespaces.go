package types

type NamespacedRequest interface {
	GetNamespace() string
}

type NamedRequest interface {
	GetName() string
}

type UIDRequest interface {
	GetUid() string
}

type ResourceRequest interface {
	GetResourceKind() string
	GetResourceName() string
}

type NamespaceHolder string

func (n NamespaceHolder) GetNamespace() string {
	return string(n)
}
